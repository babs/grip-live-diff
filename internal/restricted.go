package internal

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// allowedDotNames are the only leading-dot entries permitted without --restricted-files.
var allowedDotNames = map[string]struct{}{
	".scratchpad": {},
	".claude":     {},
	".github":     {},
}

// listedExtensions are the file extensions shown in directory listings.
var listedExtensions = map[string]struct{}{
	// Markdown
	".md": {},
	// Images
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".svg": {},
	".webp": {}, ".avif": {}, ".ico": {}, ".bmp": {},
	// Videos
	".mp4": {}, ".webm": {}, ".mov": {}, ".ogv": {}, ".m4v": {},
	// Audio
	".mp3": {}, ".wav": {}, ".ogg": {}, ".m4a": {}, ".opus": {}, ".flac": {}, ".aac": {},
}

// isLockedName reports a path component blocked by default regardless of permissions.
func isLockedName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.EqualFold(name, "cvs") {
		return true
	}
	if strings.HasPrefix(name, ".") {
		_, ok := allowedDotNames[name]
		return !ok
	}
	return false
}

// isListedEntry reports whether a directory entry should appear in HTML directory listings.
func isListedEntry(name string, isDir bool) bool {
	if isDir {
		return !strings.HasSuffix(name, revisionsSuffix)
	}
	_, ok := listedExtensions[strings.ToLower(path.Ext(name))]
	return ok
}

// guardedFS wraps http.Dir to enforce restricted path locks and filtered directory listings.
type guardedFS struct {
	dir             http.Dir
	root            string // absolute filesystem root so EvalSymlinks always returns an absolute path
	realRoot        string // canonical root for symlink containment checks
	allowRestricted bool
}

func newGuardedFS(dir http.Dir, allowRestricted bool) *guardedFS {
	root := string(dir)
	if root == "" {
		root = "."
	}
	absRoot, err := physicalAbs(root)
	if err != nil {
		absRoot = root
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}
	return &guardedFS{
		dir:             dir,
		root:            absRoot,
		realRoot:        realRoot,
		allowRestricted: allowRestricted,
	}
}

// check reports whether URL path name is blocked by a permission or name lock.
func (g *guardedFS) check(name string) (reason string, restricted bool) {
	if g.allowRestricted {
		return "", false
	}
	if filepath.Separator != '/' && strings.ContainsRune(name, filepath.Separator) {
		return "", false
	}
	if strings.ContainsRune(name, '\x00') {
		return "", false
	}
	cleaned := path.Clean("/" + name)
	if cleaned == "/" {
		return "", false
	}
	segs := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	for _, seg := range segs {
		if isLockedName(seg) {
			return fmt.Sprintf("locked name %q", seg), true
		}
	}
	cur := g.root
	for _, seg := range segs {
		cur = filepath.Join(cur, seg)
		info, err := os.Stat(cur)
		if err != nil {
			return "", false
		}
		if isRestrictedMode(info.Mode()) {
			return fmt.Sprintf("mode %04o", info.Mode().Perm()), true
		}
		if reason, ok := checkResolvedTarget(cur, g.realRoot); ok {
			return reason, true
		}
	}
	return "", false
}

// logIfRestricted logs one escaped line and reports true when path name is restricted.
func (g *guardedFS) logIfRestricted(name string) bool {
	if reason, restricted := g.check(name); restricted {
		log.Printf("restricted: %q (%s); pass --restricted-files to allow", name, reason)
		return true
	}
	return false
}

// Open blocks restricted paths with os.ErrNotExist and wraps directories to filter Readdir.
func (g *guardedFS) Open(name string) (http.File, error) {
	if _, restricted := g.check(name); restricted {
		return nil, os.ErrNotExist
	}
	f, err := g.dir.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.IsDir() {
		return f, nil
	}
	return &guardedFile{
		File:    f,
		fs:      g,
		dirPath: path.Clean("/" + name),
	}, nil
}

// guardedFile wraps a directory http.File to omit restricted and non-listed entries from Readdir.
type guardedFile struct {
	http.File
	fs      *guardedFS
	dirPath string
}

func (f *guardedFile) Readdir(count int) ([]os.FileInfo, error) {
	if count <= 0 {
		entries, err := f.File.Readdir(count)
		return f.filter(entries), err
	}
	var kept []os.FileInfo
	for len(kept) < count {
		entries, err := f.File.Readdir(count - len(kept))
		kept = append(kept, f.filter(entries)...)
		if err != nil {
			if len(kept) > 0 && errors.Is(err, io.EOF) {
				return kept, nil
			}
			return kept, err
		}
		if len(entries) == 0 {
			break
		}
	}
	return kept, nil
}

func (f *guardedFile) filter(entries []os.FileInfo) []os.FileInfo {
	if len(entries) == 0 {
		return nil
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		if f.keep(e) {
			out = append(out, e)
		}
	}
	return out
}

func (f *guardedFile) keep(info os.FileInfo) bool {
	name := info.Name()
	isSymlink := info.Mode()&os.ModeSymlink != 0
	if !f.fs.allowRestricted {
		if isLockedName(name) {
			return false
		}
		if !isSymlink && isRestrictedMode(info.Mode()) {
			return false
		}
	}
	isDir := info.IsDir()
	if isSymlink {
		entryURL := path.Join(f.dirPath, name)
		if !f.fs.allowRestricted {
			if _, restricted := f.fs.check(entryURL); restricted {
				return false
			}
		}
		fsPath := filepath.Join(f.fs.root, filepath.FromSlash(strings.TrimPrefix(entryURL, "/")))
		targetInfo, err := os.Stat(fsPath)
		if err != nil {
			return false
		}
		isDir = targetInfo.IsDir()
	}
	return isListedEntry(name, isDir)
}

// checkResolvedTarget resolves symlinks and short names (e.g. Windows 8.3) for cur and checks
// the canonical path against realRoot.
func checkResolvedTarget(cur, realRoot string) (string, bool) {
	absCur, err := filepath.Abs(cur)
	if err != nil {
		absCur = cur
	}
	resolved, err := filepath.EvalSymlinks(absCur)
	if err != nil {
		return "", false
	}
	return checkResolvedAgainstRoot(resolved, realRoot)
}

// checkResolvedAgainstRoot checks segments of resolved below its common prefix with realRoot.
// When resolved stays inside realRoot, intermediate directory modes are checked too.
func checkResolvedAgainstRoot(resolved, realRoot string) (string, bool) {
	rel, err := filepath.Rel(realRoot, resolved)
	if err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
		cur := realRoot
		for _, seg := range splitPathSegments(rel) {
			if isLockedName(seg) {
				return fmt.Sprintf("locked resolved target %q", seg), true
			}
			cur = filepath.Join(cur, seg)
			if info, serr := os.Stat(cur); serr == nil && isRestrictedMode(info.Mode()) {
				return fmt.Sprintf("resolved target mode %04o", info.Mode().Perm()), true
			}
		}
		return "", false
	}
	// Outside realRoot: check only segments below the common prefix for locked names so a
	// user's 0700 $HOME or a dotdir above realRoot does not cause false positives.
	for _, seg := range segmentsBelowCommonPrefix(realRoot, resolved) {
		if isLockedName(seg) {
			return fmt.Sprintf("locked resolved target %q", seg), true
		}
	}
	return "", false
}

// checkStartupTarget refuses an explicitly named CLI target that is restricted. When isRoot is
// true (e.g. "." or ".."), the served root's own 0?00 mode is exempted like an empty argument.
func checkStartupTarget(arg string, isRoot bool) error {
	if arg == "" {
		return nil
	}
	info, err := os.Stat(arg)
	if err != nil {
		return nil
	}
	absArg, err := physicalAbs(arg)
	if err != nil {
		absArg = filepath.Clean(arg)
	}
	if isLockedName(filepath.Base(absArg)) {
		return fmt.Errorf("refusing restricted path %q (locked name %q); pass --restricted-files to allow", arg, filepath.Base(absArg))
	}
	if isRoot {
		if resolved, rerr := filepath.EvalSymlinks(absArg); rerr == nil && isLockedName(filepath.Base(resolved)) {
			return fmt.Errorf("refusing restricted path %q (locked resolved target %q); pass --restricted-files to allow", arg, filepath.Base(resolved))
		}
		return nil
	}
	if isRestrictedMode(info.Mode()) {
		return fmt.Errorf("refusing restricted path %q (mode %04o); pass --restricted-files to allow", arg, info.Mode().Perm())
	}

	cwd, cwdErr := physicalGetwd()
	if cwdErr == nil {
		common, segs := commonPrefixAndSuffix(cwd, absArg)
		realCommon := common
		if rc, rerr := filepath.EvalSymlinks(common); rerr == nil {
			realCommon = rc
		}
		cur := common
		isRel := !filepath.IsAbs(arg)
		for _, seg := range segs {
			if isLockedName(seg) {
				return fmt.Errorf("refusing restricted path %q (locked name %q); pass --restricted-files to allow", arg, seg)
			}
			cur = filepath.Join(cur, seg)
			if isRel {
				if sinfo, serr := os.Stat(cur); serr == nil && isRestrictedMode(sinfo.Mode()) {
					return fmt.Errorf("refusing restricted path %q (mode %04o on %q); pass --restricted-files to allow", arg, sinfo.Mode().Perm(), seg)
				}
				if reason, ok := checkResolvedTarget(cur, realCommon); ok {
					return fmt.Errorf("refusing restricted path %q (%s); pass --restricted-files to allow", arg, reason)
				}
				continue
			}
			// Absolute arg: avoid tripping on 0700 ancestors above the served root (e.g. $HOME or
			// t.TempDir()), while still checking symlinks and resolved locked names on every segment.
			if linfo, lerr := os.Lstat(cur); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				if sinfo, serr := os.Stat(cur); serr == nil && isRestrictedMode(sinfo.Mode()) {
					return fmt.Errorf("refusing restricted path %q (symlink mode %04o on %q); pass --restricted-files to allow", arg, sinfo.Mode().Perm(), seg)
				}
				parentReal := filepath.Dir(cur)
				if pr, perr := filepath.EvalSymlinks(parentReal); perr == nil {
					parentReal = pr
				}
				if reason, ok := checkResolvedTarget(cur, parentReal); ok {
					return fmt.Errorf("refusing restricted path %q (%s); pass --restricted-files to allow", arg, reason)
				}
			} else if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
				for _, rseg := range segmentsBelowCommonPrefix(realCommon, resolved) {
					if isLockedName(rseg) {
						return fmt.Errorf("refusing restricted path %q (locked resolved target %q); pass --restricted-files to allow", arg, rseg)
					}
				}
			}
		}
	}

	baseDir := filepath.Dir(absArg)
	if realBase, rerr := filepath.EvalSymlinks(baseDir); rerr == nil {
		baseDir = realBase
	}
	if reason, ok := checkResolvedTarget(absArg, baseDir); ok {
		return fmt.Errorf("refusing restricted path %q (%s); pass --restricted-files to allow", arg, reason)
	}
	return nil
}

// commonPrefixAndSuffix splits target into the longest shared directory prefix with base and
// target's remaining segments below it.
func commonPrefixAndSuffix(base, target string) (prefix string, suffix []string) {
	bClean := filepath.Clean(base)
	tClean := filepath.Clean(target)
	bSegs := splitPathSegments(bClean)
	tSegs := splitPathSegments(tClean)
	i := 0
	for i < len(bSegs) && i < len(tSegs) && bSegs[i] == tSegs[i] {
		i++
	}
	vol := filepath.VolumeName(tClean)
	prefix = vol + string(filepath.Separator)
	if i > 0 {
		prefix = filepath.Join(append([]string{prefix}, tSegs[:i]...)...)
	}
	return prefix, tSegs[i:]
}

// segmentsBelowCommonPrefix returns the path segments of target after its shared prefix with base.
func segmentsBelowCommonPrefix(base, target string) []string {
	_, suffix := commonPrefixAndSuffix(base, target)
	return suffix
}

func splitPathSegments(p string) []string {
	vol := filepath.VolumeName(p)
	p = strings.TrimPrefix(p, vol)
	p = filepath.ToSlash(p)
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return nil
	}
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" && s != "." && s != ".." {
			out = append(out, s)
		}
	}
	return out
}
