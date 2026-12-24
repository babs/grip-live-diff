package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	chroma_html "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/babs/grip-live-diff/defaults"
)

const defaultHTMLTitle = "grip-live-diff - markdown preview"

// markdownPath is what the server renders as a document.
var markdownPath = regexp.MustCompile(`(?i)\.md$`)

// staticPrefix serves the embedded assets; the reload script skips it when listing resources.
const staticPrefix = "/static/"

// Diff references selectable through the ?diff= query parameter.
const (
	diffModeOpen = "open" // compare with the version served when the file was first opened
	diffModeLast = "last" // compare with the content as it was before the last change
	diffModeHead = "head" // compare with the file as committed in git HEAD
)

// Past this many distinct files the oldest baseline is dropped: without a bound the
// server retains every document it has ever served for the life of the process.
const maxTrackedPaths = 128

// snapshot holds the two reference versions of a file, plus the last content served.
type snapshot struct {
	baseline []byte
	prev     []byte
	cur      []byte
}

type Server struct {
	parser          *Parser
	boundingBox     bool
	host            string
	port            int
	browser         bool
	enableReload    bool
	restrictedFiles bool
	reload          *reloader
	settingsPath    string // "" when settings are not persisted
	registryDir     string // "" when routing is off
	reg             *registry
	regEvery        time.Duration
	out             io.Writer
	signals         chan os.Signal // tests only; nil listens to SIGINT and SIGTERM

	mu        sync.Mutex
	snapshots map[string]*snapshot
	tracked   []string // insertion order of snapshots, oldest first
}

// gitTimeout bounds the git calls: a slow repository must not hold a request open.
const gitTimeout = 5 * time.Second

// errNoCommittedVersion reports that git ran and has no HEAD version of the file —
// untracked, or the repository has no commit yet.
var errNoCommittedVersion = errors.New("no committed version")

// gitHeadContent returns the file as committed in HEAD. A missing committed version is
// reported as errNoCommittedVersion; any other failure (timeout, git unavailable) is not.
func gitHeadContent(ctx context.Context, dir http.Dir, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	// "HEAD:./name" resolves relative to -C, and the "./" also keeps a leading dash in a
	// filename from being read as an option.
	//nolint:gosec // name has already been resolved to a regular file under dir
	out, err := exec.CommandContext(ctx, "git", "-C", string(dir), "show", "HEAD:./"+strings.TrimPrefix(name, "/")).Output()
	if err != nil {
		// An ExitError with a live context is git itself answering "not there"; anything
		// else means the reference could not be read at all.
		var exitErr *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exitErr) {
			err = errNoCommittedVersion
		}
		return nil, fmt.Errorf("git show HEAD of %s: %w", name, err)
	}
	return out, nil
}

func isGitWorkTree(dir http.Dir) bool {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	//nolint:gosec // fixed arguments
	return exec.CommandContext(ctx, "git", "-C", string(dir), "rev-parse", "--is-inside-work-tree").Run() == nil
}

func NewServer(host string, port int, boundingBox bool, browser bool, enableReload bool, parser *Parser, settingsPath string) *Server {
	return &Server{
		settingsPath: settingsPath,
		regEvery:     registryEvery,
		out:          os.Stdout,
		host:         host,
		port:         port,
		boundingBox:  boundingBox,
		browser:      browser,
		enableReload: enableReload,
		parser:       parser,
		reload:       newReloader(),
		snapshots:    make(map[string]*snapshot),
	}
}

// UseRegistry turns routing on, with the instance registry in dir; "" leaves it off.
func (s *Server) UseRegistry(dir string) {
	s.registryDir = dir
}

// AllowRestrictedFiles lifts the default permission (0?00) and name (dotfiles, CVS) locks.
func (s *Server) AllowRestrictedFiles(allow bool) {
	s.restrictedFiles = allow
}

// record updates the references of path and returns them. prev only moves when the
// content actually changed, so a plain reload never consumes an iteration.
func (s *Server) record(path string, content []byte) (baseline, prev []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	snap, ok := s.snapshots[path]
	switch {
	case !ok:
		snap = &snapshot{baseline: content, prev: content, cur: content}
		s.putLocked(path, snap)
	case !bytes.Equal(snap.cur, content):
		snap.prev, snap.cur = snap.cur, content
	}
	return snap.baseline, snap.prev
}

// resetReferences makes content the new comparison point for path.
func (s *Server) resetReferences(path string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(path, &snapshot{baseline: content, prev: content, cur: content})
}

// putLocked stores snap under path, evicting the oldest entry past maxTrackedPaths.
func (s *Server) putLocked(path string, snap *snapshot) {
	if _, known := s.snapshots[path]; !known {
		s.tracked = append(s.tracked, path)
		if len(s.tracked) > maxTrackedPaths {
			delete(s.snapshots, s.tracked[0])
			s.tracked = s.tracked[1:]
		}
	}
	s.snapshots[path] = snap
}

// serveTarget splits the argument into the directory to serve and the URL path to open in it,
// empty for the README.md or the listing of the served directory. A directory is served from
// its parent, so its links leaving it (../) are served too.
func serveTarget(arg string) (directory, filename string, err error) {
	if arg == "" {
		return ".", "", nil
	}
	// Any error stops the start: a missing file or directory, or docs/ naming a file.
	info, err := os.Stat(arg)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return filepath.Dir(arg), filepath.Base(arg), nil
	}
	c := filepath.Clean(arg)
	parent := filepath.Dir(c)
	if parent == c || filepath.Base(c) == ".." {
		return c, "", nil
	}
	name := filepath.Base(c)
	if readme, err := os.Stat(filepath.Join(c, "README.md")); err == nil && !readme.IsDir() {
		return parent, name + "/README.md", nil
	}
	return parent, name + "/", nil
}

// Serve binds the port, writes the registry file, then prints the start line: an agent that
// reads the line finds the file. It returns on SIGINT or SIGTERM once the file is removed.
func (s *Server) Serve(file string) error {
	directory, filename, err := serveTarget(file)
	if err != nil {
		return err
	}
	if !s.restrictedFiles {
		if err := checkStartupTarget(file, filename == ""); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		return err
	}
	//nolint:errcheck
	defer ln.Close()
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		s.port = tcp.Port
	}
	signals := s.signals
	if signals == nil {
		signals = make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
	}

	dir := http.Dir(directory)
	fs := newGuardedFS(dir, s.restrictedFiles)
	handler := s.newHandlerWithFS(dir, fs)

	addr := fmt.Sprintf("http://%s:%d/", s.host, s.port)
	if filename == "" {
		// If README.md exists and is not restricted, open README.md at start.
		readme := "README.md"
		f, err := fs.Open(readme)
		if err == nil {
			//nolint:errcheck
			defer f.Close()
			addr, _ = url.JoinPath(addr, readme)
		}
	} else {
		// When a directory's auto-selected README.md is restricted, fall back to the listing.
		if strings.HasSuffix(filename, "/README.md") {
			if f, oerr := fs.Open(filename); oerr == nil {
				_ = f.Close()
			} else {
				filename = strings.TrimSuffix(filename, "README.md")
			}
		}
		addr, _ = url.JoinPath(addr, filename)
	}

	s.startRegistry(dir, instanceRoot(file))
	if s.reg != nil {
		defer s.reg.close()
	}

	_, _ = fmt.Fprintf(s.out, "🚀 Starting server: %s (pid %d)\n", addr, os.Getpid())

	if s.browser {
		err := Open(addr)
		if err != nil {
			_, _ = fmt.Fprintln(s.out, "❌ Error opening browser:", err)
		}
	}

	if s.enableReload {
		err := s.reload.watch(directory)
		if err != nil {
			return fmt.Errorf("watch %s: %w", directory, err)
		}
		_, _ = fmt.Fprintf(s.out, "📡 Auto-reload enabled. Files will trigger browser refresh.\n")
	} else {
		_, _ = fmt.Fprintf(s.out, "🔄 Auto-reload disabled. Use F5 to manually refresh.\n")
	}
	if s.reg != nil {
		go s.reg.run()
	}

	served := make(chan error, 1)
	go func() { served <- http.Serve(ln, handler) }() //nolint:gosec // a local preview, no timeouts as before
	select {
	case err := <-served:
		return err
	case sig := <-signals:
		return Stopped{sig}
	}
}

// Stopped is what Serve returns once a signal stopped it and the registry file is removed.
type Stopped struct{ Signal os.Signal }

func (e Stopped) Error() string { return "stopped by " + e.Signal.String() }

// startRegistry writes the file of this instance; routing stays off when it cannot.
func (s *Server) startRegistry(dir http.Dir, root string) {
	if s.registryDir == "" {
		return
	}
	g := newRegistry(s.registryDir, s.port, root, s.out)
	g.every = s.regEvery
	g.pages = func() map[string]string {
		out := map[string]string{}
		for _, page := range s.reload.openPages() {
			out[page] = pageKey(dir, page)
		}
		return out
	}
	// A change of targets is told as a change of the sidecar: the page refetches alike.
	g.notify = func(page string) {
		s.reload.broadcast(sidecarOf(page))
	}
	if err := g.start(); err != nil {
		log.Printf("instance registry off: %v", err)
		return
	}
	s.reg = g
	s.reload.onPages = g.tick
}

// peers reads the registry; empty when routing is off.
func (s *Server) peers() peers {
	if s.reg == nil {
		return peers{}
	}
	return s.reg.read()
}

func (s *Server) newHandler(dir http.Dir) http.Handler {
	return s.newHandlerWithFS(dir, newGuardedFS(dir, s.restrictedFiles))
}

func (s *Server) newHandlerWithFS(dir http.Dir, fs *guardedFS) http.Handler {
	// Probed once: it decides whether the toggle offers the "last commit" reference at all.
	hasGit := isGitWorkTree(dir)

	s.reload.setFS(fs)

	fileServer := http.FileServer(fs)
	mux := http.NewServeMux()
	mux.Handle(staticPrefix, http.FileServer(http.FS(defaults.StaticFiles)))
	// The stdlib directory listing has no <link rel="icon">, so browsers fall back to /favicon.ico.
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, defaults.StaticFiles, "static/images/favicon.ico")
	})
	if s.enableReload {
		mux.HandleFunc(reloadEndpoint, s.reload.serveWS)
	}

	regex := markdownPath
	mux.HandleFunc("/__baseline", func(w http.ResponseWriter, r *http.Request) {
		s.handleResetBaseline(w, r, fs, regex)
	})
	mux.HandleFunc("/__settings", s.handleSettings)
	mux.HandleFunc("/__annotations", func(w http.ResponseWriter, r *http.Request) {
		s.handleAnnotations(w, r, dir, fs, regex)
	})
	mux.HandleFunc("/__annotations/ready", func(w http.ResponseWriter, r *http.Request) {
		s.handleReady(w, r, dir, fs, regex)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fs.logIfRestricted(r.URL.Path)
		if regex.MatchString(r.URL.Path) {
			isFile, err := isRegularFile(fs, r.URL.Path)
			if err == nil && isFile {
				setNoCacheHeaders(w)

				bytes, err := readToString(fs, r.URL.Path)
				if err != nil {
					log.Fatal(err)
					return
				}
				htmlContent, err := s.parser.MdToHTML(bytes)
				if err != nil {
					log.Fatal(err)
					return
				}

				page, err := s.buildPage(r, dir, fs, hasGit, bytes, htmlContent)
				if err != nil {
					log.Println(err)
				}

				err = serveTemplate(w, page)
				if err != nil {
					log.Fatal(err)
					return
				}
				return
			}
		}

		isDirectory, err := isDirectory(fs, r.URL.Path)
		if err == nil && isDirectory {
			setNoCacheHeaders(w)
			stripCacheValidators(r)
		}

		fileServer.ServeHTTP(w, r)
	})

	return mux
}

func readToString(dir http.FileSystem, filename string) ([]byte, error) {
	f, err := dir.Open(filename)
	if err != nil {
		return nil, err
	}
	//nolint:errcheck
	defer f.Close()

	var buf bytes.Buffer
	_, err = buf.ReadFrom(f)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type htmlStruct struct {
	Content      template.HTML
	BoundingBox  bool
	CssCodeLight template.CSS
	CssCodeDark  template.CSS
	Title        string

	Path            string
	DiffMode        string
	HasChanges      bool
	HasGit          bool
	DiffEmpty       bool
	DiffUnavailable bool
	DiffRefMissing  bool
	DiffHref        string
	DiffTitle       string
	DiffLabel       string // note under the reference picker, only when HEAD cannot be read

	MarkReadDisabled bool
	MarkReadTitle    string

	FileHash       string
	HasAnnotations bool
	Revisions      []revisionRef // kept annotated versions, one picker row each
	ReloadScript   template.HTML
	Settings       settings
}

// revisionRef is one kept annotated version as the picker shows it: the twelve hex
// characters that name its copy, and when the copy was written.
type revisionRef struct {
	Hash  string
	Label string
}

// listRevisions returns the kept copies of target's annotated versions, oldest first.
// The time is the copy's, that is the first annotation on that version; no sidecar read,
// which could wait on an agent holding its lock.
func listRevisions(fs *guardedFS, dir http.Dir, target string) []revisionRef {
	revURL := revisionsOf(sidecarOf(target))
	if _, restricted := fs.check(revURL); restricted {
		return nil
	}
	entries, err := os.ReadDir(revisionsDir(dir, target))
	if err != nil {
		return nil
	}
	type stamped struct {
		revisionRef
		at time.Time
	}
	var found []stamped
	for _, e := range entries {
		info, err := e.Info()
		if !revisionFile.MatchString(e.Name()) || err != nil {
			continue
		}
		if _, restricted := fs.check(path.Join(revURL, e.Name())); restricted {
			continue
		}
		found = append(found, stamped{revisionRef{Hash: strings.TrimSuffix(e.Name(), ".md"), Label: info.ModTime().Local().Format("15:04")}, info.ModTime()})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].at.Before(found[j].at) })
	out := make([]revisionRef, len(found))
	for i, f := range found {
		out[i] = f.revisionRef
	}
	return out
}

// isRevisionMode tells a ?diff= value naming a kept annotated version.
func isRevisionMode(mode string) bool {
	return revisionFile.MatchString(mode + ".md")
}

func (s *Server) pageTitle(filename string) string {
	title := formatFilenameTitle(filename)
	if title == "" {
		return defaultHTMLTitle
	}
	return title
}

func formatFilenameTitle(filename string) string {
	filename = path.Base(filename)
	extension := path.Ext(filename)
	if strings.EqualFold(extension, ".md") {
		filename = strings.TrimSuffix(filename, extension)
	}

	filename = strings.Map(func(r rune) rune {
		if r == '-' || r == '_' {
			return ' '
		}
		return r
	}, filename)

	words := strings.Fields(filename)
	for i, word := range words {
		first, size := utf8.DecodeRuneInString(word)
		words[i] = string(unicode.ToUpper(first)) + word[size:]
	}
	return strings.Join(words, " ")
}

// diffControls fills the on/off toggle and the mark-as-read button. The reference itself
// is picked from the segmented control the template renders from DiffMode.
func (h *htmlStruct) diffControls() {
	if h.DiffMode == "" {
		h.DiffHref = h.Path + "?diff=" + diffModeOpen
		h.DiffTitle = "Show changes"
		return
	}
	h.DiffHref = h.Path
	h.DiffTitle = "Hide changes"

	switch {
	case h.DiffMode == diffModeHead:
		h.MarkReadDisabled = true
		h.MarkReadTitle = "The commit reference is git's to move"
	case isRevisionMode(h.DiffMode):
		h.MarkReadDisabled = true
		h.MarkReadTitle = "The annotated version is fixed"
	case h.DiffEmpty:
		h.MarkReadDisabled = true
		h.MarkReadTitle = "Nothing new to read"
	default:
		h.MarkReadTitle = "Take the current content as the new reference"
	}

	switch {
	case h.DiffRefMissing:
		h.DiffLabel = "No committed version to compare with"
	case h.DiffUnavailable:
		h.DiffLabel = "Commit reference could not be read"
	}
}

// buildPage records the served content as a reference and, in diff mode, annotates the
// rendered HTML with the changes against the requested reference.
func (s *Server) buildPage(r *http.Request, dir http.Dir, fs *guardedFS, hasGit bool, content, htmlContent []byte) (htmlStruct, error) {
	baseline, prev := s.record(r.URL.Path, content)

	page := htmlStruct{
		Content:      template.HTML(htmlContent), //nolint:gosec // rendered markdown is the payload
		BoundingBox:  s.boundingBox,
		CssCodeLight: template.CSS(getCssCode("github")),
		CssCodeDark:  template.CSS(getCssCode("github-dark")),
		Title:        s.pageTitle(r.URL.Path),
		Path:         r.URL.Path,
		HasChanges:   !bytes.Equal(baseline, content),
		HasGit:       hasGit,
		FileHash:     fileHash(content),
		Settings:     loadSettings(s.settingsPath),
	}
	if s.enableReload {
		page.ReloadScript = reloadScript
	}
	// A stat, not a read: rendering must never wait on an agent holding the sidecar lock.
	if _, restricted := fs.check(sidecarOf(r.URL.Path)); !restricted {
		if info, err := os.Stat(sidecarPath(dir, r.URL.Path)); err == nil {
			page.HasAnnotations = info.Size() > 0
		}
	}

	page.Revisions = listRevisions(fs, dir, r.URL.Path)

	var reference []byte
	switch mode := r.URL.Query().Get("diff"); {
	case isRevisionMode(mode):
		// Reaped since the link was made (or remembered by the browser): since open, like
		// HEAD without git.
		page.DiffMode, reference = diffModeOpen, baseline
		revFileURL := path.Join(revisionsOf(sidecarOf(r.URL.Path)), mode+".md")
		if !fs.logIfRestricted(revFileURL) {
			if kept, err := os.ReadFile(filepath.Join(revisionsDir(dir, r.URL.Path), mode+".md")); err == nil { //nolint:gosec // name is twelve hex characters under our directory
				page.DiffMode, reference = mode, kept
			}
		}
	case mode == diffModeOpen:
		page.DiffMode, reference = diffModeOpen, baseline
	case mode == diffModeLast:
		page.DiffMode, reference = diffModeLast, prev
	case mode == diffModeHead:
		if !hasGit {
			// The toggle comes back to the last reference used, which may be HEAD from
			// another directory: stay in diff mode rather than silently showing nothing.
			page.DiffMode, reference = diffModeOpen, baseline
			break
		}
		page.DiffMode = diffModeHead
		head, err := gitHeadContent(r.Context(), dir, r.URL.Path)
		if err != nil {
			page.DiffUnavailable = true
			page.DiffRefMissing = errors.Is(err, errNoCommittedVersion)
		}
		reference = head
	}

	switch {
	case page.DiffMode == "" || page.DiffUnavailable:
	case bytes.Equal(reference, content):
		page.DiffEmpty = true
	default:
		referenceHTML, err := s.parser.MdToHTML(reference)
		if err != nil {
			// The diff is a convenience: serve the plain document rather than nothing.
			page.DiffMode = ""
			page.diffControls()
			return page, fmt.Errorf("render reference version of %s: %w", r.URL.Path, err)
		}
		page.Content = template.HTML(DiffHTML(referenceHTML, htmlContent)) //nolint:gosec // idem
	}

	page.diffControls()
	return page, nil
}

// handleResetBaseline promotes the content currently on disk to the new comparison point.
func (s *Server) handleResetBaseline(w http.ResponseWriter, r *http.Request, fs *guardedFS, regex *regexp.Regexp) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}

	target := r.FormValue("path")
	if !isMarkdownTarget(target, regex) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	if fs.logIfRestricted(target) {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	content, err := readToString(fs, target)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	s.resetReferences(target, content)

	// Come back in the diff mode the reader was in, so marking as read does not
	// silently drop them out of diff view.
	redirect := target
	switch mode := r.FormValue("diff"); mode {
	case diffModeOpen, diffModeLast:
		redirect += "?diff=" + mode
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

func serveTemplate(w http.ResponseWriter, html htmlStruct) error {
	w.Header().Set("Content-Type", "text/html")
	tmpl, err := template.ParseFS(defaults.Templates, "templates/layout.html")
	if err != nil {
		return err
	}
	err = tmpl.Execute(w, html)
	return err
}

func getCssCode(style string) string {
	buf := new(strings.Builder)
	formatter := chroma_html.New(chroma_html.WithClasses(true))
	s := styles.Get(style)
	_ = formatter.WriteCSS(buf, s)
	return buf.String()
}

func setNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

func stripCacheValidators(r *http.Request) {
	r.Header.Del("If-Modified-Since")
	r.Header.Del("If-None-Match")
}

func isDirectory(dir http.FileSystem, name string) (bool, error) {
	file, err := dir.Open(name)
	if err != nil {
		return false, err
	}
	//nolint:errcheck
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return false, err
	}

	return info.IsDir(), nil
}

func isRegularFile(dir http.FileSystem, name string) (bool, error) {
	file, err := dir.Open(name)
	if err != nil {
		return false, err
	}
	//nolint:errcheck
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return false, err
	}

	return !info.IsDir(), nil
}
