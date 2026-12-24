package internal

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func writeFileMode(t *testing.T, dir, rel, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func newRestrictedHandler(dir string, allowRestricted, enableReload bool) (*Server, http.Handler) {
	s := NewServer("localhost", 6419, false, false, enableReload, NewParser(), "")
	s.AllowRestrictedFiles(allowRestricted)
	return s, s.newHandler(http.Dir(dir))
}

func getStatusAndBody(h http.Handler, target string) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec.Code, rec.Body.String()
}

// 014-AC1: owner-only files (0600, 0400, 0700) return 404, log --restricted-files, and stay out of listings.
func TestRestrictedOwnerOnlyModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits only")
	}

	dir := t.TempDir()
	writeFileMode(t, dir, "ok.md", "# ok\n", 0o644)
	cases := []struct {
		name string
		mode os.FileMode
	}{
		{"secret600.md", 0o600},
		{"key400.md", 0o400},
		{"script700.md", 0o700},
		{"secret600.txt", 0o600},
	}
	for _, tc := range cases {
		writeFileMode(t, dir, tc.name, "private\n", tc.mode)
	}

	_, h := newRestrictedHandler(dir, false, false)
	for _, tc := range cases {
		logs := captureLog(t)
		code, _ := getStatusAndBody(h, "/"+tc.name)
		if code != http.StatusNotFound {
			t.Fatalf("GET /%s (mode %04o): expected 404, got %d", tc.name, tc.mode, code)
		}
		if !strings.Contains(logs.String(), "--restricted-files") {
			t.Fatalf("GET /%s: expected log mentioning --restricted-files, got %q", tc.name, logs.String())
		}
		if strings.Count(logs.String(), "--restricted-files") != 1 {
			t.Fatalf("GET /%s: expected single log line, got %q", tc.name, logs.String())
		}
	}

	code, listing := getStatusAndBody(h, "/")
	if code != http.StatusOK {
		t.Fatalf("GET /: expected 200, got %d", code)
	}
	if !strings.Contains(listing, "ok.md") {
		t.Fatalf("expected ok.md in listing, got %q", listing)
	}
	for _, tc := range cases {
		if strings.Contains(listing, tc.name) {
			t.Fatalf("did not expect restricted %s in listing: %q", tc.name, listing)
		}
	}
}

// 014-AC2: 0644 file inside a 0700 subdir returns 404; 0644 file directly under a 0700 served root returns 200.
func TestRestrictedSubdirVsRootMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits only")
	}

	t.Parallel()

	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "public.md", "# public\n", 0o644)

	privDir := filepath.Join(root, "private")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "private/doc.md", "# inside 0700\n", 0o644)
	if err := os.Chmod(privDir, 0o700); err != nil {
		t.Fatal(err)
	}

	_, h := newRestrictedHandler(root, false, false)

	if code, _ := getStatusAndBody(h, "/public.md"); code != http.StatusOK {
		t.Fatalf("GET /public.md under 0700 root: expected 200, got %d", code)
	}
	for _, target := range []string{"/private", "/private/", "/private/doc.md"} {
		if code, _ := getStatusAndBody(h, target); code != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d", target, code)
		}
	}
	_, listing := getStatusAndBody(h, "/")
	if strings.Contains(listing, "private") {
		t.Fatalf("did not expect 0700 subdir in parent listing: %q", listing)
	}
}

// 014-AC3: symlinks pointing to 0600 files, 0700 subdirs, or locked names return 404 and stay out of listings.
func TestRestrictedSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}

	t.Parallel()

	root := t.TempDir()
	writeFileMode(t, root, "ok.md", "# ok\n", 0o644)
	writeFileMode(t, root, "secret.md", "# secret\n", 0o600)
	writeFileMode(t, root, ".env", "SECRET=1\n", 0o644)
	writeFileMode(t, root, ".git/config", "[core]\n", 0o644)

	privDir := filepath.Join(root, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "priv/inpriv.md", "# priv\n", 0o644)
	if err := os.Chmod(privDir, 0o700); err != nil {
		t.Fatal(err)
	}

	links := map[string]string{
		"link-ok.md":       "ok.md",
		"link-600.md":      "secret.md",
		"link-env.md":      ".env",
		"link-git.md":      ".git/config",
		"link-priv.md":     "priv/inpriv.md",
		"link-dangling.md": ".env.missing",
	}
	for name, target := range links {
		if err := os.Symlink(filepath.Join(root, filepath.FromSlash(target)), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}

	_, h := newRestrictedHandler(root, false, false)

	if code, _ := getStatusAndBody(h, "/link-ok.md"); code != http.StatusOK {
		t.Fatalf("GET /link-ok.md: expected 200, got %d", code)
	}
	for _, blocked := range []string{"link-600.md", "link-env.md", "link-git.md", "link-priv.md", "link-dangling.md"} {
		if code, _ := getStatusAndBody(h, "/"+blocked); code != http.StatusNotFound {
			t.Fatalf("GET /%s: expected 404, got %d", blocked, code)
		}
	}

	_, listing := getStatusAndBody(h, "/")
	if !strings.Contains(listing, "link-ok.md") {
		t.Fatalf("expected link-ok.md in listing, got %q", listing)
	}
	for _, blocked := range []string{"link-600.md", "link-env.md", "link-git.md", "link-priv.md", "link-dangling.md"} {
		if strings.Contains(listing, blocked) {
			t.Fatalf("did not expect %s in listing: %q", blocked, listing)
		}
	}
}

// 014-AC4: dotfiles, dotdirs, and CVS return 404 and stay out of listings.
func TestRestrictedLockedNames(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	lockedPaths := []string{
		".env",
		".env.local",
		".git/config",
		".svn/entries",
		".hg/dirstate",
		".ssh/config",
		"CVS/Root",
		"sub/cvs/root",
	}
	for _, rel := range lockedPaths {
		writeFileMode(t, root, rel, "data\n", 0o644)
	}

	_, h := newRestrictedHandler(root, false, false)
	for _, rel := range append(lockedPaths, ".git", ".git/", ".svn", ".hg", ".ssh", "CVS", "CVS/", "sub/cvs") {
		if code, _ := getStatusAndBody(h, "/"+rel); code != http.StatusNotFound {
			t.Fatalf("GET /%s: expected 404, got %d", rel, code)
		}
	}

	_, listing := getStatusAndBody(h, "/")
	for _, name := range []string{".env", ".git", ".svn", ".hg", ".ssh", "CVS"} {
		if strings.Contains(listing, name) {
			t.Fatalf("did not expect %s in root listing: %q", name, listing)
		}
	}
	_, subListing := getStatusAndBody(h, "/sub/")
	if strings.Contains(subListing, "cvs") {
		t.Fatalf("did not expect cvs in sub listing: %q", subListing)
	}
}

// 014-AC5: allowlisted dotdirs (.scratchpad, .claude, .github) remain served and listed,
// while restricted files inside them still return 404.
func TestRestrictedAllowlistedDotDirs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	allowed := []string{
		".scratchpad/note.md",
		".claude/plan.md",
		".github/docs/logo.svg",
	}
	for _, rel := range allowed {
		writeFileMode(t, root, rel, "ok\n", 0o644)
	}
	writeFileMode(t, root, ".scratchpad/.env", "SECRET=1\n", 0o644)
	writeFileMode(t, root, ".scratchpad/secret.md", "# secret\n", 0o600)

	_, h := newRestrictedHandler(root, false, false)
	for _, rel := range allowed {
		if code, _ := getStatusAndBody(h, "/"+rel); code != http.StatusOK {
			t.Fatalf("GET /%s: expected 200, got %d", rel, code)
		}
	}
	_, listing := getStatusAndBody(h, "/")
	for _, dirName := range []string{".scratchpad", ".claude", ".github"} {
		if !strings.Contains(listing, dirName) {
			t.Fatalf("expected %s in root listing, got %q", dirName, listing)
		}
	}
	if code, _ := getStatusAndBody(h, "/.scratchpad/.env"); code != http.StatusNotFound {
		t.Fatalf("GET /.scratchpad/.env: expected 404, got %d", code)
	}
	if runtime.GOOS != "windows" {
		if code, _ := getStatusAndBody(h, "/.scratchpad/secret.md"); code != http.StatusNotFound {
			t.Fatalf("GET /.scratchpad/secret.md: expected 404, got %d", code)
		}
	}
}

// 014-AC6: all auxiliary endpoints return 404 with the same body as a missing file on restricted
// markdown files, /reload_ws drops restricted res dirs, and 0600 ancillary files are not leaked.
func TestRestrictedEndpointsAndReload(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFileMode(t, root, "ok.md", "# ok\n", 0o644)
	writeFileMode(t, root, ".hidden.md", "# hidden\n", 0o644)
	writeFileMode(t, root, ".git/doc.md", "# git\n", 0o644)
	writeFileMode(t, root, "secret.md", "# secret\n", 0o600)
	writeFileMode(t, root, "id_rsa", "PRIVATE KEY\n", 0o600)

	privDir := filepath.Join(root, "secrets")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "secrets/pic.png", "png", 0o644)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(privDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	s, h := newRestrictedHandler(root, false, true)
	targets := []string{"/.hidden.md", "/.git/doc.md"}
	if runtime.GOOS != "windows" {
		targets = append(targets, "/secret.md")
	}

	doReq := func(req *http.Request) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// Capture reference 404 responses for a missing file so restricted responses match byte-for-byte.
	missPath := "/definitely-missing.md"
	missBaselineCode, missBaselineBody := func() (int, string) {
		form := url.Values{"path": {missPath}}
		req := httptest.NewRequest(http.MethodPost, "/__baseline", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return doReq(req)
	}()
	missAnnGetCode, missAnnGetBody := doReq(httptest.NewRequest(http.MethodGet, "/__annotations?path="+url.QueryEscape(missPath), nil))
	missAnnPutCode, missAnnPutBody := doReq(httptest.NewRequest(http.MethodPut, "/__annotations?path="+url.QueryEscape(missPath), strings.NewReader(`{"annotations":[]}`)))
	missReadyPostCode, missReadyPostBody := doReq(httptest.NewRequest(http.MethodPost, "/__annotations/ready?path="+url.QueryEscape(missPath), nil))
	missReadyDelCode, missReadyDelBody := doReq(httptest.NewRequest(http.MethodDelete, "/__annotations/ready?path="+url.QueryEscape(missPath), nil))
	missWSCode, missWSBody := doReq(httptest.NewRequest(http.MethodGet, reloadEndpoint+"?page="+url.QueryEscape(missPath), nil))
	missWSNonMDCode, missWSNonMDBody := doReq(httptest.NewRequest(http.MethodGet, reloadEndpoint+"?page=/missing-nonmd", nil))

	for _, target := range targets {
		form := url.Values{"path": {target}}
		req := httptest.NewRequest(http.MethodPost, "/__baseline", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if code, body := doReq(req); code != http.StatusNotFound || code != missBaselineCode || body != missBaselineBody {
			t.Fatalf("POST /__baseline %s: got (%d, %q), want (%d, %q)", target, code, body, missBaselineCode, missBaselineBody)
		}

		if code, body := doReq(httptest.NewRequest(http.MethodGet, "/__annotations?path="+url.QueryEscape(target), nil)); code != http.StatusNotFound || code != missAnnGetCode || body != missAnnGetBody {
			t.Fatalf("GET /__annotations %s: got (%d, %q), want (%d, %q)", target, code, body, missAnnGetCode, missAnnGetBody)
		}

		if code, body := doReq(httptest.NewRequest(http.MethodPut, "/__annotations?path="+url.QueryEscape(target), strings.NewReader(`{"annotations":[]}`))); code != http.StatusNotFound || code != missAnnPutCode || body != missAnnPutBody {
			t.Fatalf("PUT /__annotations %s: got (%d, %q), want (%d, %q)", target, code, body, missAnnPutCode, missAnnPutBody)
		}

		if code, body := doReq(httptest.NewRequest(http.MethodPost, "/__annotations/ready?path="+url.QueryEscape(target), nil)); code != http.StatusNotFound || code != missReadyPostCode || body != missReadyPostBody {
			t.Fatalf("POST /__annotations/ready %s: got (%d, %q), want (%d, %q)", target, code, body, missReadyPostCode, missReadyPostBody)
		}
		if code, body := doReq(httptest.NewRequest(http.MethodDelete, "/__annotations/ready?path="+url.QueryEscape(target), nil)); code != http.StatusNotFound || code != missReadyDelCode || body != missReadyDelBody {
			t.Fatalf("DELETE /__annotations/ready %s: got (%d, %q), want (%d, %q)", target, code, body, missReadyDelCode, missReadyDelBody)
		}

		if code, body := doReq(httptest.NewRequest(http.MethodGet, reloadEndpoint+"?page="+url.QueryEscape(target), nil)); code != http.StatusNotFound || code != missWSCode || body != missWSBody {
			t.Fatalf("GET /reload_ws %s: got (%d, %q), want (%d, %q)", target, code, body, missWSCode, missWSBody)
		}
	}

	// Non-markdown restricted paths on /reload_ws must also match missing non-markdown body (no oracle).
	for _, probe := range []string{"/id_rsa", "/secrets", "/.git"} {
		if code, body := doReq(httptest.NewRequest(http.MethodGet, reloadEndpoint+"?page="+url.QueryEscape(probe), nil)); code != missWSNonMDCode || body != missWSNonMDBody {
			t.Fatalf("GET /reload_ws %s: got (%d, %q), want (%d, %q)", probe, code, body, missWSNonMDCode, missWSNonMDBody)
		}
	}

	// /<name>/index.html must match a missing path (301 redirect) to avoid an existence oracle.
	missIdxCode, missIdxBody := doReq(httptest.NewRequest(http.MethodGet, "/missing/index.html", nil))
	for _, probe := range []string{"/id_rsa/index.html", "/secrets/index.html", "/.git/index.html"} {
		if code, body := doReq(httptest.NewRequest(http.MethodGet, probe, nil)); code != missIdxCode || body != missIdxBody {
			t.Fatalf("GET %s: got (%d, %q), want (%d, %q)", probe, code, body, missIdxCode, missIdxBody)
		}
	}

	// Verify /reload_ws drops restricted res paths from subscriptions, even under missing parents.
	if err := s.reload.watch(root); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	q := url.Values{
		"page": {"/ok.md"},
		"res":  {"/.git/doc.md", "/secrets/pic.png", "/missing/.git/x.png"},
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + reloadEndpoint + "?" + q.Encode()
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial /reload_ws for ok.md: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	defer func() { _ = conn.Close() }()

	eventually(t, "/ watched", func() bool { return followers(s.reload, "/") == 1 })
	s.reload.subMu.Lock()
	_, gitWatched := s.reload.subs["/.git"]
	_, missingGitWatched := s.reload.subs["/missing/.git"]
	_, secretsWatched := s.reload.subs["/secrets"]
	s.reload.subMu.Unlock()

	if gitWatched || missingGitWatched {
		t.Fatal("expected /.git and /missing/.git NOT to be watched")
	}
	if runtime.GOOS != "windows" && secretsWatched {
		t.Fatal("expected /secrets (0700) NOT to be watched")
	}
}

// 014-AC6: restricted (0600/0700) sidecar, ready file, and kept revisions of a public doc must not
// leak or be deleted via HTTP endpoints.
func TestRestrictedAncillaryFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits only")
	}
	t.Parallel()

	root := t.TempDir()
	writeFileMode(t, root, "doc.md", "# public\n", 0o644)
	sidecar := writeFileMode(t, root, "doc.annotations.json5", `{"version":2,"file":"doc.md","trigger":"manual","annotations":[{"id":"a1","exact":null,"file_hash":"sha256:0123456789ab","thread":[{"by":"reader","at":"2026-12-24T10:00:00Z","text":"TOP_SECRET_NOTE"}]}]}`, 0o600)
	revFile := writeFileMode(t, root, "doc.annotations.d/0123456789ab.md", "# TOP_SECRET_REV\n", 0o600)
	readyFile := writeFileMode(t, root, "doc.annotations.ready", `{"sent_at":"2026-12-24T10:00:00Z","pid":null}`, 0o600)

	_, h := newRestrictedHandler(root, false, false)

	// ?diff=<hash> must not read the 0600 kept revision, expose it in the picker, or advertise HasAnnotations.
	code, body := getStatusAndBody(h, "/doc.md?diff=0123456789ab")
	if code != http.StatusOK {
		t.Fatalf("GET /doc.md?diff=0123456789ab: expected 200 fallback, got %d", code)
	}
	if strings.Contains(body, "TOP_SECRET_REV") || strings.Contains(body, "diff=0123456789ab") || !strings.Contains(body, `class="toolbar-row annotations-nav" hidden`) {
		t.Fatalf("restricted ancillary data leaked in rendered page: %q", body)
	}

	// /__annotations and /__annotations/ready must refuse reading or writing a 0600 sidecar.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__annotations?path=/doc.md", nil))
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "TOP_SECRET_NOTE") {
		t.Fatalf("GET /__annotations on 0600 sidecar: got (%d, %q)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__annotations/ready?path=/doc.md", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /__annotations/ready on 0600 sidecar: expected 404, got %d", rec.Code)
	}

	// With a 0644 sidecar and 0600 ready + 0600 revision, PUT /__annotations must not delete them.
	if err := os.Chmod(sidecar, 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__annotations/ready?path=/doc.md", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /__annotations/ready on 0600 ready file: expected 404, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__annotations?path=/doc.md", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"none"`) {
		t.Fatalf("GET /__annotations with 0600 ready file: expected ready none, got (%d, %q)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/__annotations?path=/doc.md", strings.NewReader(`{"annotations":[],"trigger":"auto"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /__annotations: expected 200, got (%d, %q)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("PUT /__annotations deleted 0600 ready file: %v", err)
	}
	if _, err := os.Stat(revFile); err != nil {
		t.Fatalf("PUT /__annotations deleted 0600 revision copy: %v", err)
	}

	// With a 0700 revisions directory holding a 0644 copy, PUT /__annotations must not list its revisions.
	if err := os.Chmod(revFile, 0o644); err != nil {
		t.Fatal(err)
	}
	revDir := filepath.Dir(revFile)
	if err := os.Chmod(revDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(revDir, 0o755) })
	writeFileMode(t, root, "doc.annotations.json5", `{"version":2,"file":"doc.md","trigger":"manual","annotations":[{"id":"a1","exact":null,"file_hash":"sha256:0123456789ab","thread":[{"by":"reader","at":"2026-12-24T10:00:00Z","text":"ok"}]}]}`, 0o644)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/__annotations?path=/doc.md", strings.NewReader(`{"trigger":"manual"}`)))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "0123456789ab.md") {
		t.Fatalf("PUT /__annotations leaked 0700 revisions dir: (%d, %q)", rec.Code, rec.Body.String())
	}
}

// 014-AC7: Serve refuses restricted CLI targets before binding, and skips a 0600 README.md to open the directory.
func TestRestrictedStartupAndReadmeFallback(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFileMode(t, root, "secret.md", "# secret\n", 0o600)
	writeFileMode(t, root, ".env", "A=1\n", 0o644)
	writeFileMode(t, root, ".git/HEAD", "ref: refs/heads/main\n", 0o644)
	privDir := filepath.Join(root, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(privDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	restrictedArgs := []string{
		filepath.Join(root, ".env"),
		filepath.Join(root, ".git"),
		filepath.Join(root, ".git", "HEAD"),
	}
	if runtime.GOOS != "windows" {
		restrictedArgs = append(restrictedArgs,
			filepath.Join(root, "secret.md"),
			privDir,
		)
	}
	for _, arg := range restrictedArgs {
		s := NewServer("localhost", 0, false, false, false, NewParser(), "")
		err := s.Serve(arg)
		if err == nil || !strings.Contains(err.Error(), "--restricted-files") {
			t.Fatalf("Serve(%q): expected error mentioning --restricted-files, got %v", arg, err)
		}
	}

	// Directory whose README.md is 0600 starts and opens the directory listing instead of /README.md.
	if runtime.GOOS != "windows" {
		docs := filepath.Join(root, "docs")
		if err := os.Mkdir(docs, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFileMode(t, docs, "README.md", "# private readme\n", 0o600)
		s := NewServer("localhost", 0, false, false, false, NewParser(), "")
		s.signals = make(chan os.Signal, 1)
		out := newSyncBuffer()
		s.out = out
		done := make(chan error, 1)
		go func() { done <- s.Serve(docs) }()
		select {
		case <-out.started:
		case err := <-done:
			t.Fatalf("Serve returned early: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for start line")
		}
		s.signals <- os.Interrupt
		if err := <-done; !errors.As(err, new(Stopped)) {
			t.Fatalf("expected Stopped error, got %v", err)
		}
		if strings.Contains(out.String(), "README.md") {
			t.Fatalf("expected directory URL without README.md, got %q", out.String())
		}
		if !strings.Contains(out.String(), "/docs/") {
			t.Fatalf("expected /docs/ in start line, got %q", out.String())
		}
	}
}

// 014-AC8: --restricted-files unlocks 0?00 permissions, dotfiles/dotdirs, and CVS across GET, endpoints, and startup.
func TestAllowRestrictedFilesFlag(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFileMode(t, root, "secret.md", "# secret\n", 0o600)
	writeFileMode(t, root, ".env", "KEY=val\n", 0o644)
	writeFileMode(t, root, ".git/config", "[core]\n", 0o644)
	writeFileMode(t, root, "CVS/Root", ":local:/cvs\n", 0o644)
	privDir := filepath.Join(root, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "priv/doc.md", "# inside priv\n", 0o644)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(privDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	_, h := newRestrictedHandler(root, true, true)
	for _, target := range []string{"/secret.md", "/.env", "/.git/config", "/CVS/Root", "/priv/doc.md"} {
		if code, _ := getStatusAndBody(h, target); code != http.StatusOK {
			t.Fatalf("with AllowRestrictedFiles: GET %s expected 200, got %d", target, code)
		}
	}

	// Endpoints work on secret.md when unlocked.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__annotations?path=/secret.md", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("with AllowRestrictedFiles: GET /__annotations expected 200, got %d", rec.Code)
	}

	// Listing shows restricted dirs and .md, still omits non-media/non-md files like .env.
	_, listing := getStatusAndBody(h, "/")
	for _, want := range []string{"secret.md", ".git", "CVS", "priv"} {
		if !strings.Contains(listing, want) {
			t.Fatalf("with AllowRestrictedFiles: expected %s in listing, got %q", want, listing)
		}
	}
	if strings.Contains(listing, ".env") {
		t.Fatalf("expected non-listed .env to stay out of listing even with AllowRestrictedFiles: %q", listing)
	}

	// Serve starts cleanly on a restricted target when unlocked.
	s := NewServer("localhost", 0, false, false, false, NewParser(), "")
	s.AllowRestrictedFiles(true)
	s.signals = make(chan os.Signal, 1)
	out := newSyncBuffer()
	s.out = out
	done := make(chan error, 1)
	go func() { done <- s.Serve(filepath.Join(root, "secret.md")) }()
	select {
	case <-out.started:
	case err := <-done:
		t.Fatalf("Serve with AllowRestrictedFiles failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for start line")
	}
	s.signals <- os.Interrupt
	if err := <-done; !errors.As(err, new(Stopped)) {
		t.Fatalf("expected Stopped error, got %v", err)
	}
}

// 014-AC9: directory listing includes only dirs (excluding *.annotations.d), .md, images, videos, and audio;
// direct GET on non-restricted files of other extensions returns 200.
func TestFilteredDirectoryListingAndDirectGet(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	listedFiles := []string{
		"doc.md",
		"UPPER.MD",
		"pic.png",
		"clip.mp4",
		"sound.ogg",
	}
	unlistedFiles := []string{
		"doc.annotations.json5",
		"main.go",
		"notes.txt",
		"spec.pdf",
	}
	for _, name := range append(listedFiles, unlistedFiles...) {
		writeFileMode(t, root, name, "content\n", 0o644)
	}
	for _, dirName := range []string{"sub", "doc.annotations.d"} {
		if err := os.Mkdir(filepath.Join(root, dirName), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	_, h := newRestrictedHandler(root, false, false)
	code, listing := getStatusAndBody(h, "/")
	if code != http.StatusOK {
		t.Fatalf("GET /: expected 200, got %d", code)
	}
	for _, want := range append(listedFiles, "sub") {
		if !strings.Contains(listing, want) {
			t.Fatalf("expected %s in listing, got %q", want, listing)
		}
	}
	for _, drop := range append(unlistedFiles, "doc.annotations.d") {
		if strings.Contains(listing, drop) {
			t.Fatalf("did not expect %s in listing: %q", drop, listing)
		}
	}

	for _, direct := range []string{"/main.go", "/notes.txt", "/spec.pdf"} {
		if code, _ := getStatusAndBody(h, direct); code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", direct, code)
		}
	}

	// Paginated Readdir(2) collects all kept entries without returning prematurely on filtered chunks.
	gfs := newGuardedFS(http.Dir(root), false)
	f, err := gfs.Open("/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	var got []string
	for {
		chunk, rerr := f.Readdir(2)
		for _, info := range chunk {
			got = append(got, info.Name())
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("Readdir(2): %v", rerr)
		}
		if len(chunk) == 0 {
			t.Fatal("Readdir(2) returned empty slice without io.EOF")
		}
	}
	wantCount := len(listedFiles) + 1 // + sub
	if len(got) != wantCount {
		t.Fatalf("Readdir(2) collected %d entries (%v), expected %d", len(got), got, wantCount)
	}
}

// Covers relative CLI startup paths, symlinked startup targets, Serve("") with 0600 README.md,
// and symlinks resolving outside the served root (014-AC3, 014-AC7).
func TestRestrictedRelativeStartupAndOutsideSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and Unix modes")
	}

	outside := t.TempDir()
	writeFileMode(t, outside, ".ssh/id_rsa.pub", "ssh-ed25519 AAAA\n", 0o644)
	writeFileMode(t, outside, "pub/ok.md", "# outside ok\n", 0o644)

	root := t.TempDir()
	writeFileMode(t, root, "README.md", "# private readme\n", 0o600)
	writeFileMode(t, root, ".git/HEAD", "ref: refs/heads/main\n", 0o644)
	writeFileMode(t, root, ".env", "A=1\n", 0o644)
	priv := filepath.Join(root, "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, root, "priv/doc.md", "# doc\n", 0o644)
	if err := os.Chmod(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, ".ssh", "id_rsa.pub"), filepath.Join(root, "link-ssh.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "pub", "ok.md"), filepath.Join(root, "link-outside-ok.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".env"), filepath.Join(root, "link-env.md")); err != nil {
		t.Fatal(err)
	}

	_, h := newRestrictedHandler(root, false, false)
	if code, _ := getStatusAndBody(h, "/link-ssh.md"); code != http.StatusNotFound {
		t.Fatalf("symlink outside root to .ssh/id_rsa.pub: expected 404, got %d", code)
	}
	if code, _ := getStatusAndBody(h, "/link-outside-ok.md"); code != http.StatusOK {
		t.Fatalf("symlink outside root to pub/ok.md: expected 200, got %d", code)
	}

	t.Chdir(root)
	if err := checkStartupTarget("", true); err != nil {
		t.Fatalf("checkStartupTarget empty: %v", err)
	}
	for _, rel := range []string{".git/HEAD", "priv/doc.md", "link-env.md", "link-ssh.md"} {
		if err := checkStartupTarget(rel, false); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
			t.Fatalf("checkStartupTarget(%q): expected restricted error, got %v", rel, err)
		}
	}
	if err := checkStartupTarget("link-outside-ok.md", false); err != nil {
		t.Fatalf("checkStartupTarget(link-outside-ok.md): %v", err)
	}

	// Serve("") with a 0600 README.md falls back to opening "/".
	s := NewServer("localhost", 0, false, false, false, NewParser(), "")
	s.signals = make(chan os.Signal, 1)
	out := newSyncBuffer()
	s.out = out
	done := make(chan error, 1)
	go func() { done <- s.Serve("") }()
	select {
	case <-out.started:
	case err := <-done:
		t.Fatalf("Serve('') returned early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for start line")
	}
	s.signals <- os.Interrupt
	if err := <-done; !errors.As(err, new(Stopped)) {
		t.Fatalf("expected Stopped, got %v", err)
	}
	if strings.Contains(out.String(), "README.md") {
		t.Fatalf("expected Serve('') to skip 0600 README.md, got %q", out.String())
	}

	// Relative roots ("" and ".") must still block relative symlinks into 0700 subdirs.
	if err := os.Symlink("priv/doc.md", filepath.Join(root, "rel-link-priv.md")); err != nil {
		t.Fatal(err)
	}
	for _, dirArg := range []http.Dir{"", ".", http.Dir(root)} {
		srv := NewServer("localhost", 6419, false, false, false, NewParser(), "")
		h := srv.newHandler(dirArg)
		if code, _ := getStatusAndBody(h, "/rel-link-priv.md"); code != http.StatusNotFound {
			t.Fatalf("dir=%q GET /rel-link-priv.md: expected 404, got %d", dirArg, code)
		}
	}

	// Intermediate symlinked directories in CLI startup targets must be refused (relative and absolute).
	if err := os.Symlink(".git", filepath.Join(root, "alias-git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("priv", filepath.Join(root, "alias-priv")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"rel-link-priv.md",
		"alias-git/HEAD",
		"alias-priv/doc.md",
		filepath.Join(root, "alias-git", "HEAD"),
		filepath.Join(root, "alias-priv", "doc.md"),
	} {
		if err := checkStartupTarget(target, false); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
			t.Fatalf("checkStartupTarget(%q): expected restricted error, got %v", target, err)
		}
	}

	// "." and ".." targeting an actual 0700 directory are allowed (matching empty arg),
	// while "." inside .git or a symlink to .git is refused, and "../priv/doc.md" from a sibling dir is refused.
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkStartupTarget(".", true); err != nil {
		t.Fatalf("checkStartupTarget('.') in 0700 dir: expected nil, got %v", err)
	}
	pub := filepath.Join(root, "pub")
	if err := os.Mkdir(pub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(pub)
	if err := checkStartupTarget("..", true); err != nil {
		t.Fatalf("checkStartupTarget('..') into 0700 dir: expected nil, got %v", err)
	}
	if err := checkStartupTarget("../priv/doc.md", false); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
		t.Fatalf("checkStartupTarget('../priv/doc.md'): expected restricted error, got %v", err)
	}
	t.Chdir(filepath.Join(root, ".git"))
	if err := checkStartupTarget(".", true); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
		t.Fatalf("checkStartupTarget('.') inside .git: expected restricted error, got %v", err)
	}
	t.Chdir(filepath.Join(root, "alias-git"))
	if err := checkStartupTarget(".", true); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
		t.Fatalf("checkStartupTarget('.') inside alias-git -> .git: expected restricted error, got %v", err)
	}
}

// 014-AC1: denial logging escapes control characters and newlines (prevents log/ANSI injection).
func TestRestrictedLogEscapesControlChars(t *testing.T) {
	root := t.TempDir()
	_, h := newRestrictedHandler(root, false, false)

	logs := captureLog(t)
	code, _ := getStatusAndBody(h, "/.x%0a2026/12/24%20FORGED%1b%5B31mRED")
	if code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", code)
	}
	got := logs.String()
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("expected single log line, got %q", got)
	}
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("raw ESC byte leaked into server log: %q", got)
	}
}

// 014-AC1, 014-AC2, 014-AC7: from a symlinked cwd with lexical $PWD, relative ".." paths
// must guard the same physical parent directory that http.Dir("..") opens.
func TestRestrictedSymlinkedCwdParentTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and Unix modes")
	}

	tmp := t.TempDir()
	realProj := filepath.Join(tmp, "real", "proj")
	realSub := filepath.Join(realProj, "sub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, realProj, "ok.md", "# ok\n", 0o644)
	writeFileMode(t, realProj, "secret.md", "# secret\n", 0o600)
	privDir := filepath.Join(realProj, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, realProj, "priv/doc.md", "# priv\n", 0o644)
	if err := os.Chmod(privDir, 0o700); err != nil {
		t.Fatal(err)
	}

	lnkParent := filepath.Join(tmp, "lnk")
	if err := os.MkdirAll(lnkParent, 0o755); err != nil {
		t.Fatal(err)
	}
	lnkSub := filepath.Join(lnkParent, "sub")
	if err := os.Symlink(realSub, lnkSub); err != nil {
		t.Fatal(err)
	}

	t.Chdir(lnkSub)
	t.Setenv("PWD", lnkSub)

	// http.Dir("..") serves the physical parent (realProj); restricted files there must 404.
	srv := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	h := srv.newHandler(http.Dir(".."))
	if code, _ := getStatusAndBody(h, "/ok.md"); code != http.StatusOK {
		t.Fatalf("GET /ok.md via http.Dir('..') from symlinked cwd: expected 200, got %d", code)
	}
	for _, target := range []string{"/secret.md", "/priv/doc.md"} {
		if code, _ := getStatusAndBody(h, target); code != http.StatusNotFound {
			t.Fatalf("GET %s via http.Dir('..') from symlinked cwd: expected 404, got %d", target, code)
		}
	}

	// CLI startup via ".." must refuse restricted targets in the physical parent.
	for _, arg := range []string{"../secret.md", "../priv/doc.md"} {
		if err := checkStartupTarget(arg, false); err == nil || !strings.Contains(err.Error(), "--restricted-files") {
			t.Fatalf("checkStartupTarget(%q) from symlinked cwd: expected restricted error, got %v", arg, err)
		}
	}
}
