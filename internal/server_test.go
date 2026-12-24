package internal

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// diffFixture serves docPath out of a temp dir and lets the test rewrite it on the fly.
type diffFixture struct {
	t       *testing.T
	dir     string
	handler http.Handler
}

const docPath = "/doc.md"

// Attribute order and spacing are the template's business, not the assertion's.
var (
	markReadDisabled = regexp.MustCompile(`<button[^>]*mark-read[^>]*\bdisabled`)
	markReadForm     = regexp.MustCompile(`<form[^>]*class="mark-read-form"`)
)

func newDiffFixture(t *testing.T, content string) *diffFixture {
	t.Helper()

	f := &diffFixture{t: t, dir: t.TempDir()}
	f.handler = NewServer("localhost", 6419, false, false, false, NewParser(), "").newHandler(http.Dir(f.dir))
	f.write(content)
	return f
}

// newGitDiffFixture commits the initial content, so ?diff=head has a reference. The repo
// must exist before the handler is built: that is when the git work tree is probed.
func newGitDiffFixture(t *testing.T, content string, commit bool) *diffFixture {
	t.Helper()

	f := &diffFixture{t: t, dir: t.TempDir()}
	f.write(content)
	f.git("init", "-q")
	if commit {
		f.git("add", "doc.md")
		f.git("-c", "user.email=grip-live-diff@test", "-c", "user.name=grip-live-diff",
			"-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")
	}
	f.handler = NewServer("localhost", 6419, false, false, false, NewParser(), "").newHandler(http.Dir(f.dir))
	return f
}

func (f *diffFixture) git(args ...string) {
	f.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", f.dir}, args...)...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v (%s)", args, err, out)
	}
}

func (f *diffFixture) write(content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "doc.md"), []byte(content), 0o644); err != nil {
		f.t.Fatalf("write doc.md: %v", err)
	}
}

func (f *diffFixture) get(target string) string {
	f.t.Helper()

	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	if recorder.Code != http.StatusOK {
		f.t.Fatalf("GET %s: expected status %d, got %d", target, http.StatusOK, recorder.Code)
	}
	return recorder.Body.String()
}

func (f *diffFixture) reset(path string, mode ...string) *httptest.ResponseRecorder {
	f.t.Helper()

	form := url.Values{"path": {path}}
	if len(mode) > 0 {
		form.Set("diff", mode[0])
	}
	body := strings.NewReader(form.Encode())
	req := httptest.NewRequest(http.MethodPost, "/__baseline", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, req)
	return recorder
}

func TestDiffModeAnnotatesChangesSinceOpen(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)

	f.write("# Title\n\nalpha charlie\n")
	body := f.get(docPath + "?diff=open")

	if !strings.Contains(body, `<ins class="gg-ins">charlie</ins>`) {
		t.Fatalf("expected the new word to be marked as inserted, got %q", body)
	}
	if !strings.Contains(body, `<del class="gg-del">bravo`) {
		t.Fatalf("expected the replaced word to be marked as deleted, got %q", body)
	}
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=open"`) {
		t.Fatalf("expected the picker to select the open reference, got %q", body)
	}
	if strings.Count(body, `aria-current="page"`) != 1 {
		t.Fatalf("expected exactly one current reference, got %q", body)
	}
	// The redirect back into the same mode depends on this hidden field.
	if !strings.Contains(body, `name="diff" value="open"`) {
		t.Fatalf("expected the mark-as-read form to carry the diff mode, got %q", body)
	}
	if markReadDisabled.MatchString(body) {
		t.Fatalf("expected an active mark-as-read button when there are changes, got %q", body)
	}
}

func TestNormalModeCarriesNoDiffMarkup(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)

	f.write("# Title\n\nalpha charlie\n")
	body := f.get(docPath)

	if strings.Contains(body, "gg-ins") || strings.Contains(body, "gg-del") {
		t.Fatalf("expected no diff markup outside diff mode, got %q", body)
	}
	if !strings.Contains(body, "diff-toggle-changed") {
		t.Fatalf("expected the toggle to be flagged as changed, got %q", body)
	}
}

func TestDiffLastOnlyShowsTheMostRecentEdit(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")
	f.get(docPath)
	f.write("# Title\n\ndelta charlie\n")
	f.get(docPath)

	since := f.get(docPath + "?diff=open")
	if !strings.Contains(since, `<ins class="gg-ins">delta charlie</ins>`) {
		t.Fatalf("expected both edits against the opened version, got %q", since)
	}

	last := f.get(docPath + "?diff=last")
	if !strings.Contains(last, `<ins class="gg-ins">delta</ins>`) {
		t.Fatalf("expected the last edit to be marked, got %q", last)
	}
	if strings.Contains(last, "charlie</ins>") {
		t.Fatalf("expected the earlier edit not to be marked, got %q", last)
	}
}

// A reload without an edit must not shift the "previous version" reference, otherwise the
// last-edit diff would silently degrade to "nothing changed".
func TestReloadWithoutEditKeepsThePreviousReference(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")
	f.get(docPath)
	f.get(docPath)
	f.get(docPath)

	body := f.get(docPath + "?diff=last")
	if !strings.Contains(body, `<ins class="gg-ins">charlie</ins>`) {
		t.Fatalf("expected the last edit to still be visible after reloads, got %q", body)
	}
}

func TestDiffModeWithoutChangesReportsNothing(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)

	body := f.get(docPath + "?diff=open")
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=open"`) {
		t.Fatalf("expected the picker to select the open reference, got %q", body)
	}
	if strings.Contains(body, "gg-ins") || strings.Contains(body, "gg-del") {
		t.Fatalf("expected no diff markup for an unchanged file, got %q", body)
	}
	// Nothing to acknowledge: the mark-as-read button must not call for a click.
	if !markReadDisabled.MatchString(body) {
		t.Fatalf("expected a disabled mark-as-read button on an empty diff, got %q", body)
	}
}

func TestDiffHeadComparesWithTheLastCommit(t *testing.T) {
	t.Parallel()

	f := newGitDiffFixture(t, "# Title\n\nalpha bravo\n", true)
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")

	body := f.get(docPath + "?diff=" + diffModeHead)
	if !strings.Contains(body, `<ins class="gg-ins">charlie</ins>`) {
		t.Fatalf("expected the uncommitted change to be marked, got %q", body)
	}
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=head"`) {
		t.Fatalf("expected the picker to select the commit reference, got %q", body)
	}
	// The git reference is not ours to move: the button stays, greyed out, so the reader
	// sees why rather than wondering where it went.
	if !markReadDisabled.MatchString(body) {
		t.Fatalf("expected a disabled mark-as-read button against the commit reference, got %q", body)
	}
}

// A file the repository does not know about has no committed version: say so instead of
// reporting the whole document as new.
func TestDiffHeadOnAnUntrackedFileReportsNoReference(t *testing.T) {
	t.Parallel()

	f := newGitDiffFixture(t, "# Title\n\nalpha bravo\n", false)
	f.get(docPath)

	body := f.get(docPath + "?diff=" + diffModeHead)
	if !strings.Contains(body, "No committed version to compare with") {
		t.Fatalf("expected the missing-reference banner, got %q", body)
	}
	if strings.Contains(body, "gg-ins") || strings.Contains(body, "gg-del") {
		t.Fatalf("expected no diff markup without a reference, got %q", body)
	}
}

// A git that cannot run is a broken reference, not a missing one: the banner must not
// claim the file was never committed.
func TestDiffHeadWithBrokenGitReportsUnreadableReference(t *testing.T) {
	f := newGitDiffFixture(t, "# Title\n\nalpha bravo\n", true)
	f.get(docPath)

	t.Setenv("PATH", "")
	body := f.get(docPath + "?diff=" + diffModeHead)
	if !strings.Contains(body, "Commit reference could not be read") {
		t.Fatalf("expected the unreadable-reference banner, got %q", body)
	}
	if strings.Contains(body, "no committed version") {
		t.Fatalf("expected no missing-version claim when git is broken, got %q", body)
	}
}

// The toggle reopens the last reference used, which may be HEAD remembered from another
// directory: outside a repository that must land on "since open", not on a plain page.
func TestDiffHeadOutsideAGitRepositoryFallsBackToOpen(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	if isGitWorkTree(http.Dir(f.dir)) {
		t.Skip("TMPDIR sits inside a git work tree: this test needs a directory outside any repository")
	}

	body := f.get(docPath + "?diff=" + diffModeHead)
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=open"`) {
		t.Fatalf("expected the picker to fall back to the open reference, got %q", body)
	}
	if !strings.Contains(body, "diff-ref-disabled") {
		t.Fatalf("expected the commit reference to be offered greyed out, got %q", body)
	}
}

func TestResetBaselineClearsTheChangedState(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")
	f.get(docPath)

	recorder := f.reset(docPath)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("expected status %d, got %d", http.StatusSeeOther, recorder.Code)
	}
	if got := recorder.Header().Get("Location"); got != docPath {
		t.Fatalf("expected a redirect back to %s, got %q", docPath, got)
	}

	body := f.get(docPath + "?diff=open")
	// An empty diff disables the mark-as-read button: that is the "all read" signal.
	if !markReadDisabled.MatchString(body) {
		t.Fatalf("expected the reset to clear the changes, got %q", body)
	}
}

func TestResetBaselineStaysInTheCurrentDiffMode(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")
	f.get(docPath)

	for mode, want := range map[string]string{
		diffModeOpen: docPath + "?diff=" + diffModeOpen,
		diffModeLast: docPath + "?diff=" + diffModeLast,
		// Unknown or empty modes fall back to the plain document.
		diffModeHead: docPath,
		"bogus":      docPath,
		"":           docPath,
	} {
		if got := f.reset(docPath, mode).Header().Get("Location"); got != want {
			t.Fatalf("mode %q: expected a redirect to %q, got %q", mode, want, got)
		}
	}
}

// Mermaid, MathJax and highlighted code must survive diff mode: annotating their content
// would stop them from rendering at all.
func TestDiffModeLeavesRenderedBlocksIntact(t *testing.T) {
	t.Parallel()

	const doc = "# Doc\n\n```mermaid\ngraph TD;\nA-->%s;\n```\n\nInline $\\sqrt{%s}$ math.\n\n" +
		"```go\nfmt.Println(\"%s\")\n```\n"

	f := newDiffFixture(t, fmt.Sprintf(doc, "B", "3x-1", "hello"))
	f.get(docPath)

	f.write(fmt.Sprintf(doc, "C", "4x-1", "world"))
	body := f.get(docPath + "?diff=open")

	if !strings.Contains(body, "<pre class=\"mermaid\">graph TD;\nA--&gt;C;\n</pre>") {
		t.Fatalf("expected the new mermaid block to stay intact, got %q", body)
	}
	if !strings.Contains(body, `<span class="math inline">\(\sqrt{4x-1}\)</span>`) {
		t.Fatalf("expected the new math span to stay intact, got %q", body)
	}
	if !strings.Contains(body, `<ins class="gg-ins">&#34;world&#34;</ins>`) {
		t.Fatalf("expected the code change to be annotated, got %q", body)
	}
	for _, opening := range []string{"<pre class=\"mermaid\"><ins", `<span class="math inline"><ins`} {
		if strings.Contains(body, opening) {
			t.Fatalf("expected no annotation inside %q, got %q", opening, body)
		}
	}
}

func TestResetBaselineRefusesCrossOriginRequests(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	f.get(docPath)
	f.write("# Title\n\nalpha charlie\n")
	f.get(docPath)

	body := strings.NewReader(url.Values{"path": {docPath}}.Encode())
	req := httptest.NewRequest(http.MethodPost, "/__baseline", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")

	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d", http.StatusForbidden, recorder.Code)
	}

	if page := f.get(docPath + "?diff=open"); !strings.Contains(page, "gg-ins") {
		t.Fatalf("expected the reference to survive the refused request, got %q", page)
	}
}

func TestResetBaselineRejectsForeignTargets(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n")

	for _, target := range []string{"//evil.example/doc.md", "https://evil.example/doc.md", "/doc.txt", "/missing.md"} {
		if code := f.reset(target).Code; code == http.StatusSeeOther {
			t.Fatalf("expected %q to be rejected, got status %d", target, code)
		}
	}

	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/__baseline?path="+docPath, nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected GET to be refused, got status %d", recorder.Code)
	}
}

func TestDirectoryListingIgnoresCacheValidators(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "README.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	server := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	handler := server.newHandler(http.Dir(tmpDir))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-Modified-Since", time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, recorder.Code)
	}
	if got := recorder.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("expected Cache-Control to disable storage, got %q", got)
	}
	if !strings.Contains(recorder.Body.String(), "README.md") {
		t.Fatalf("expected directory listing body to mention README.md, got %q", recorder.Body.String())
	}
}

func TestRegularFileStillSupportsConditionalRequests(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "plain.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write plain.txt: %v", err)
	}

	server := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	handler := server.newHandler(http.Dir(tmpDir))

	req := httptest.NewRequest(http.MethodGet, "/plain.txt", nil)
	req.Header.Set("If-Modified-Since", time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNotModified {
		t.Fatalf("expected status %d, got %d", http.StatusNotModified, recorder.Code)
	}
}

func TestMarkdownResponsesDisableCaching(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "README.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	server := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	handler := server.newHandler(http.Dir(tmpDir))

	req := httptest.NewRequest(http.MethodGet, "/README.md", nil)
	req.Header.Set("If-Modified-Since", time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, recorder.Code)
	}
	if got := recorder.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("expected Cache-Control to disable storage, got %q", got)
	}
	if got := recorder.Header().Get("Content-Type"); got != "text/html" {
		t.Fatalf("expected text/html response, got %q", got)
	}
	if !strings.Contains(recorder.Body.String(), "Hello") {
		t.Fatalf("expected rendered markdown response to contain document content, got %q", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "<title>README</title>") {
		t.Fatalf("expected filename-based HTML title, got %q", recorder.Body.String())
	}
}

func TestFormatFilenameTitle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{name: "humanizes separators", filename: "my-guide_v2.md", want: "My Guide V2"},
		{name: "uses basename", filename: "/docs/getting-started.md", want: "Getting Started"},
		{name: "preserves acronym", filename: "README.md", want: "README"},
		{name: "strips uppercase extension", filename: "release_notes.MD", want: "Release Notes"},
		{name: "collapses separators and whitespace", filename: "  release---notes__v2.md", want: "Release Notes V2"},
		{name: "supports unicode", filename: "überblick-plan.md", want: "Überblick Plan"},
		{name: "falls back for empty stem", filename: ".md", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatFilenameTitle(tt.filename); got != tt.want {
				t.Fatalf("formatFilenameTitle(%q) = %q, want %q", tt.filename, got, tt.want)
			}
		})
	}
}

func TestFilenameTitleResponses(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	files := []string{"my-guide_v2.md", "unsafe-<script>.md", "---.md"}
	for _, filename := range files {
		if err := os.WriteFile(filepath.Join(tmpDir, filename), []byte("# Hello\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", filename, err)
		}
	}

	server := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	handler := server.newHandler(http.Dir(tmpDir))

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "humanized title", path: "/my-guide_v2.md", want: "<title>My Guide V2</title>"},
		{name: "escaped title", path: "/unsafe-%3Cscript%3E.md", want: "<title>Unsafe &lt;script&gt;</title>"},
		{name: "empty title fallback", path: "/---.md", want: "<title>" + defaultHTMLTitle + "</title>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, tt.path, nil)
			handler.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusOK {
				t.Fatalf("expected status %d, got %d", http.StatusOK, recorder.Code)
			}
			if !strings.Contains(recorder.Body.String(), tt.want) {
				t.Fatalf("expected response to contain %q, got %q", tt.want, recorder.Body.String())
			}
		})
	}
}

// The page title comes from the request path, and html/template is the only thing
// escaping it since the switch away from text/template: pin that it still does.
func TestPageTitleIsEscaped(t *testing.T) {
	dir := t.TempDir()
	// No slash: the payload must survive as one path segment, which is the only shape a
	// filename can take anyway.
	name := `<script>alert(1)&"x".md`
	if err := os.WriteFile(filepath.Join(dir, name), []byte("# hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handler := NewServer("localhost", 6419, false, false, false, NewParser(), "").newHandler(http.Dir(dir))

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, (&url.URL{Path: "/" + name}).String(), nil))

	body := w.Body.String()
	if !strings.Contains(body, `<title>&lt;script&gt;alert(1)&amp;&#34;x&#34;</title>`) {
		t.Errorf("title not escaped, got:\n%s", body[:min(len(body), 400)])
	}
	if strings.Contains(body, "<title><script>") {
		t.Error("raw markup reached the title")
	}
}

func TestSnapshotsAreBounded(t *testing.T) {
	dir := t.TempDir()
	total := maxTrackedPaths + 10
	for i := range total {
		name := fmt.Sprintf("doc%03d.md", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("# hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := NewServer("localhost", 6419, false, false, false, NewParser(), "")
	h := s.newHandler(http.Dir(dir))
	for i := range total {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/doc%03d.md", i), nil))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.snapshots) != maxTrackedPaths || len(s.tracked) != maxTrackedPaths {
		t.Errorf("kept %d snapshots / %d tracked, want %d", len(s.snapshots), len(s.tracked), maxTrackedPaths)
	}
	if _, ok := s.snapshots["/doc000.md"]; ok {
		t.Error("oldest baseline was not evicted")
	}
	if _, ok := s.snapshots[fmt.Sprintf("/doc%03d.md", total-1)]; !ok {
		t.Error("newest baseline was evicted")
	}
}

// scroll-keep.js finds the form by class and silently no-ops without it, so the
// template contract has to be pinned here.
func TestMarkAsReadFormIsWiredToScrollKeep(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	body := f.get(docPath + "?diff=open")

	if !markReadForm.MatchString(body) {
		t.Fatalf("expected the mark-read form to carry the scroll-keep class, got %q", body)
	}
	if want := `<script src="/static/js/scroll-keep.js"></script>`; !strings.Contains(body, want) {
		t.Fatalf("expected %q in the diff page, got %q", want, body)
	}
}

// The minimap script doubles the article's DOM: it must only ship when a diff is on.
func TestMinimapShipsOnlyInDiffMode(t *testing.T) {
	t.Parallel()

	f := newDiffFixture(t, "# Title\n\nalpha bravo\n")
	plain, diff := f.get(docPath), f.get(docPath+"?diff=open")

	for _, want := range []string{`<script src="/static/js/minimap.js"></script>`, `id="minimap-toggle"`} {
		if strings.Contains(plain, want) {
			t.Fatalf("expected no %q without diff mode, got %q", want, plain)
		}
		if !strings.Contains(diff, want) {
			t.Fatalf("expected %q in diff mode, got %q", want, diff)
		}
	}
}

// A kept annotated version is a diff reference of its own: the picker offers it, the diff
// runs against it, and a copy reaped since falls back to since open.
func TestDiffAgainstAnAnnotatedVersion(t *testing.T) {
	t.Parallel()

	v1 := "# Title\n\nalpha bravo\n"
	f := newDiffFixture(t, v1)
	f.get(docPath)
	f.put(`[{"exact":"bravo","thread":[{"by":"reader","text":"drop this"}]}]`)
	hash := strings.TrimSuffix(revisionName(hashOf(v1)), ".md")

	f.write("# Title\n\nalpha charlie\n")
	body := f.get(docPath + "?diff=" + hash)
	if !strings.Contains(body, `<del class="gg-del">bravo`) || !strings.Contains(body, `<ins class="gg-ins">charlie</ins>`) {
		t.Fatalf("expected the diff against the annotated version, got %q", body)
	}
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=`+hash+`"`) || !strings.Contains(body, ">annotated · ") {
		t.Fatalf("expected the picker to offer and select the annotated version, got %q", body)
	}
	if strings.Count(body, `aria-current="page"`) != 1 || !markReadDisabled.MatchString(body) {
		t.Fatalf("expected one current reference and mark-as-read disabled, got %q", body)
	}

	// The row is there whatever the reference shown; a reaped or unknown copy falls back.
	if body := f.get(docPath + "?diff=open"); strings.Count(body, ">annotated · ") != 1 {
		t.Fatalf("expected the annotated row in the picker, got %q", body)
	}
	body = f.get(docPath + "?diff=000000000000")
	if !strings.Contains(body, `diff-ref-active" aria-current="page" href="`+docPath+`?diff=open"`) {
		t.Fatalf("expected an unknown version to fall back to since open, got %q", body)
	}
	f.put(`[]`)
	if body := f.get(docPath + "?diff=" + hash); strings.Contains(body, ">annotated · ") || !strings.Contains(body, `href="`+docPath+`?diff=open"`) {
		t.Fatalf("expected no row and a fallback once the copy is reaped, got %q", body)
	}
}

func TestFaviconIsServedAtTheRootForTheDirectoryListing(t *testing.T) {
	f := newDiffFixture(t, "# doc\n")
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /favicon.ico: got %d, want 200", recorder.Code)
	}
	if ct := recorder.Header().Get("Content-Type"); !strings.Contains(ct, "icon") {
		t.Fatalf("Content-Type %q, want an icon type", ct)
	}
}

func TestServeTarget(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	for _, d := range []string{docs, filepath.Join(root, "bare"), filepath.Join(root, "assets")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(docs, "README.md"), []byte("# docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "assets", "a.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	for _, tc := range []struct {
		arg, dir, file string
		fails          bool
	}{
		{"", ".", "", false},
		{docs, root, "docs/README.md", false},
		{docs + sep, root, "docs/README.md", false},
		{filepath.Join(root, "bare"), root, "bare/", false},
		{filepath.Join(docs, "README.md"), docs, "README.md", false},
		{filepath.Join(root, "missing.md"), "", "", true},
		{filepath.Join(root, "missing"), "", "", true},
		{filepath.Join(root, "missing") + sep, "", "", true},
		{filepath.Join(docs, "README.md") + sep, "", "", true},
	} {
		dir, file, err := serveTarget(tc.arg)
		if (err != nil) != tc.fails || dir != tc.dir || file != tc.file {
			t.Errorf("serveTarget(%q): expected (%q, %q, error %v), got (%q, %q, %v)", tc.arg, tc.dir, tc.file, tc.fails, dir, file, err)
		}
	}

	// docs/README.md links ../assets/a.png: served, the root being the parent of docs/.
	dir, _, err := serveTarget(docs)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewServer("localhost", 6419, false, false, false, NewParser(), "").newHandler(http.Dir(dir))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/assets/a.png", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected ../assets/a.png from docs/ served, got %d", recorder.Code)
	}
}
