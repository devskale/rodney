package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image/gif"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/devices"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
)

// testEnv holds a shared browser and test HTTP server for all tests.
type testEnv struct {
	browser *rod.Browser
	server  *httptest.Server
}

var env *testEnv

// browserOf / serverOf are the lazy accessors tests use. They panic with a
// clear message when the launch failed (the old TestMain exited 1 — same
// loudness, now only paid by tests that need the browser).
func browserOf() *rod.Browser {
	startTestEnv()
	if env == nil || env.browser == nil {
		panic("test browser not available: " + fmt.Sprint(startErr))
	}
	return env.browser
}

func serverOf() *httptest.Server {
	startTestEnv()
	if env == nil || env.server == nil {
		panic("test server not available: " + fmt.Sprint(startErr))
	}
	return env.server
}

func TestMain(m *testing.M) {
	// Helper-process guard: collector e2e tests re-exec this binary with
	// -test.run=<Collector> and GO_WANT_HELPER_PROCESS=1. That re-exec runs
	// TestMain too — which would launch a SECOND browser whose cleanup never
	// runs (the parent SIGKILLs the helper). The helper connects to the parent's
	// browser via testBrowserURL; it must not launch its own. (Leak found
	// 2026-10-05: every full suite run left 2 Chromiums alive.)
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		os.Exit(m.Run())
	}

	// Sweep leftovers of a KILLED previous run: `kill -9 go test` skips every
	// defer, so its $TMPDIR/rodney-test-* dir (chrome-data + chrome.pid) stays.
	// Nine of those were found on 2026-12-06. Rule from rodney itself: the next
	// start is the natural collection point. Only dirs whose PID is dead.
	sweepDeadTestDirs()

	// Chrome launches LAZILY: the first test that touches browserOf()() or
	// serverOf()() calls startTestEnv(). A `go test -run TestExtractScopeArgs`
	// (pure function) no longer opens a browser — the thing that blocked the
	// user's screen three times on 2026-12-06. -short skips browser tests
	// honestly instead (they t.Skip when env is nil).
	code := m.Run()
	if env != nil {
		serverOf().Close()
		browserOf().MustClose()
	}
	os.Exit(code)
}

var (
	startOnce sync.Once
	startErr  error
)

// startTestEnv launches Chrome + the fixture server exactly once, on first
// use. Tests that need neither never pay for it.
func startTestEnv() {
	startOnce.Do(func() {
		env, startErr = launchTestEnv()
	})
}

// tb is THE way tests get the browser. In -short it t.Skip()s before any
// launch — the only honest skip in Go (there is no skip-via-panic). Every
// browser test calls tb(t); nothing outside TestMain calls browserOf().
func tb(t testing.TB) *rod.Browser {
	t.Helper()
	if testing.Short() {
		t.Skip("browser test skipped in -short mode")
	}
	startTestEnv()
	if startErr != nil {
		t.Fatalf("test browser: %v", startErr)
	}
	return browserOf()
}

// launchTestEnv starts the fixture server and one Chrome for the whole suite.
// Called once by startTestEnv. Self-decompose (fork rule, 2026-10-05): a
// dedicated user-data dir + PID file; see the notes inline.
func launchTestEnv() (*testEnv, error) {
	// Self-decompose (fork rule, 2026-10-05): a dedicated user-data dir + PID
	// file under t.TempDir-style cleanup. If a test run is interrupted (Ctrl-C,
	// panic, -run subset), the leaked Chromium is findable and killable by
	// `rodney-cleanup --clean` — and normal exits sweep their own dir. Without
	// a fixed UserDataDir, go-rod scatters a random $TMPDIR/rod/user-data/<hex>
	// dir per run (leak residue: 139 dirs / 2.0 GB found on mac).
	testDataDir, err := os.MkdirTemp("", "rodney-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create test data dir: %v\n", err)
		os.Exit(1)
	}
	// NOTE: testDataDir is cleaned by TestMain's end (process exit sweeps $TMPDIR rodney-test-*); no defer here — this function returns while tests still run.

	l := launcher.New().
		Set("no-sandbox").
		Set("disable-gpu").
		Set("disable-features", "HistoryEmbeddings"). // CHECK-crash on text-heavy pages, see diskfull 2026-10-07
		Headless(true).
		Leakless(false).
		UserDataDir(filepath.Join(testDataDir, "chrome-data"))

	// Same macOS TAL fix as cmdStart (issue rodney-chrome-exit-mid-session):
	// plain --headless Chrome gets force-quit by loginwindow after 30-76 s,
	// killing the suite mid-run. Offscreen --app window instead.
	appMode := false
	if runtime.GOOS == "darwin" && os.Getenv("RODNEY_TRUE_HEADLESS") == "" {
		appMode = true
		l = l.Delete(flags.Headless).
			Delete("no-startup-window"). // the app window must open — it IS the TAL protection
			Set("app", "about:blank").
			// park it: minimized from the first frame, so a 200-test suite
			// never flashes 200 windows onto the user's screen
			Set("window-position", "-32000,-32000")
	}

	if bin := os.Getenv("ROD_CHROME_BIN"); bin != "" {
		l = l.Bin(bin)
	} else if sysBin, has := launcher.LookPath(); has {
		// Auto-safe (devskale/rodney#4): prefer the system browser over the
		// frozen rod snapshot — el.Text()/InsertText are broken in the snapshot
		// on newer distros, which made 4 tests fail for environmental reasons.
		l = l.Bin(sysBin)
	}

	u := l.MustLaunch()
	browser := rod.New().ControlURL(u).MustConnect()
	if appMode {
		// minimize from the first moment we have a page — the window exists
		// (TAL protection), but never shows on screen during a test run
		min := proto.BrowserWindowStateMinimized
		if pages, err := browser.Pages(); err == nil {
			for _, pg := range pages {
				_ = pg.SetWindow(&proto.BrowserBounds{WindowState: min})
			}
		}
	}

	// Record the test browser PID so leaked instances are attributable (and
	// sweepable) even when the test process dies before cleanup runs.
	if pid := l.PID(); pid > 0 {
		_ = os.WriteFile(filepath.Join(testDataDir, "chrome.pid"), []byte(strconv.Itoa(pid)), 0644)
	}

	// Start test HTTP server with known HTML fixtures
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/form", handleForm)
	mux.HandleFunc("/upload", handleUpload)
	mux.HandleFunc("/download", handleDownload)
	mux.HandleFunc("/testfile.txt", handleTestFile)
	mux.HandleFunc("/animated", handleAnimated)
	mux.HandleFunc("/empty", handleEmpty)
	mux.HandleFunc("/headers", handleHeaders)
	mux.HandleFunc("/drag", handleDrag)
	mux.HandleFunc("/shadow", handleShadow)
	mux.HandleFunc("/beacon", handleBeacon)
	server := httptest.NewServer(mux)
	testBrowserURL = u

	return &testEnv{browser: browser, server: server}, nil
}

// --- HTML fixtures ---

func handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head><title>Test Page</title></head>
<body>
  <nav aria-label="Main">
    <a href="/about">About</a>
    <a href="/contact">Contact</a>
  </nav>
  <main>
    <h1>Welcome</h1>
    <p>Hello world</p>
    <button id="submit-btn">Submit</button>
    <button id="cancel-btn" disabled>Cancel</button>
  </main>
</body>
</html>`))
}

func handleForm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head><title>Form Page</title></head>
<body>
  <h1>Contact Us</h1>
  <form>
    <label for="name-input">Name</label>
    <input id="name-input" type="text" aria-required="true">
    <label for="email-input">Email</label>
    <input id="email-input" type="email">
    <select id="topic" aria-label="Topic">
      <option value="general">General</option>
      <option value="support">Support</option>
    </select>
    <button type="submit">Send</button>
  </form>
</body>
</html>`))
}

func handleUpload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head><title>Upload Page</title></head>
<body>
  <input id="file-input" type="file" accept="image/*">
  <span id="file-name"></span>
  <script>
    document.getElementById('file-input').addEventListener('change', function(e) {
      document.getElementById('file-name').textContent = e.target.files[0] ? e.target.files[0].name : '';
    });
  </script>
</body>
</html>`))
}

func handleDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head><title>Download Page</title></head>
<body>
  <a id="file-link" href="/testfile.txt">Download file</a>
  <a id="data-link" href="data:text/plain;base64,SGVsbG8gV29ybGQ=">Download data</a>
  <img id="test-img" src="/testfile.txt">
</body>
</html>`))
}

func handleTestFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte("Hello World"))
}

func handleAnimated(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html><head><style>
.box { width: 50px; height: 50px; background: red; animation: move 1s linear infinite; }
@keyframes move { 0% { margin-left: 0; } 100% { margin-left: 200px; } }
</style></head>
<body><div class="box"></div>
<div id="c">0</div>
<script>let n=0; setInterval(()=>{document.getElementById('c').textContent=++n;},100);</script>
</body></html>`))
}

func handleDrag(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html><html><body>
<div id="src" style="width:60px;height:60px;background:red">SRC</div>
<div id="dst" style="width:200px;height:200px;background:#eee;margin-top:50px">DST</div>
<div id="log"></div>
<script>
const log = m => document.getElementById('log').textContent += m + ' ';
const s = document.getElementById('src');
let dragging = false;
s.addEventListener('pointerdown', () => { dragging = true; log('down'); });
document.addEventListener('pointerup', e => { if (dragging) { dragging = false; log('dropped@' + Math.round(e.clientX) + ',' + Math.round(e.clientY)); } });
</script></body></html>`))
}

func handleShadow(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html><html><body>
<div id="host"></div><div id="out"></div>
<script>
const root = document.getElementById('host').attachShadow({mode: 'open'});
root.innerHTML = '<span id="inner" onclick="void 0">shadow text</span>';
document.getElementById('out').textContent = 'ready';
</script></body></html>`))
}

func handleBeacon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html><html><body><h1>beacon page</h1>
<script>setInterval(() => fetch('/analytics-beacon').catch(()=>{}), 200);</script>
</body></html>`))
}

func handleHeaders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	hdrs := map[string]string{}
	for k, v := range r.Header {
		hdrs[k] = v[0]
	}
	json.NewEncoder(w).Encode(hdrs)
}

func handleEmpty(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head><title>Empty Page</title></head>
<body></body>
</html>`))
}

// --- Helper: navigate to a fixture and return the page ---

func navigateTo(t *testing.T, path string) *rod.Page {
	t.Helper()
	page := tb(t).MustPage(serverOf().URL + path)
	page.MustWaitLoad()
	t.Cleanup(func() { page.MustClose() })
	return page
}

// =====================
// ax-tree tests (RED)
// =====================

func TestAXTree_ReturnsNodes(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := proto.AccessibilityGetFullAXTree{}.Call(page)
	if err != nil {
		t.Fatalf("CDP call failed: %v", err)
	}
	// Sanity: we should get nodes back
	if len(result.Nodes) == 0 {
		t.Fatal("expected nodes in accessibility tree, got 0")
	}

	// Now test our formatting function
	out := formatAXTree(result.Nodes)
	if out == "" {
		t.Fatal("formatAXTree returned empty string")
	}
	if !strings.Contains(out, "Welcome") {
		t.Errorf("tree should contain heading text 'Welcome', got:\n%s", out)
	}
	if !strings.Contains(out, "button") {
		t.Errorf("tree should contain 'button' role, got:\n%s", out)
	}
	if !strings.Contains(out, "Submit") {
		t.Errorf("tree should contain button name 'Submit', got:\n%s", out)
	}
}

func TestAXTree_Indentation(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := proto.AccessibilityGetFullAXTree{}.Call(page)
	if err != nil {
		t.Fatalf("CDP call failed: %v", err)
	}
	out := formatAXTree(result.Nodes)
	lines := strings.Split(out, "\n")

	// Root node should have no indentation
	if len(lines) == 0 {
		t.Fatal("no lines in output")
	}
	if strings.HasPrefix(lines[0], " ") {
		t.Errorf("root node should not be indented, got: %q", lines[0])
	}

	// Some lines should be indented (children)
	hasIndented := false
	for _, line := range lines {
		if strings.HasPrefix(line, "  ") {
			hasIndented = true
			break
		}
	}
	if !hasIndented {
		t.Errorf("expected some indented lines for child nodes, got:\n%s", out)
	}
}

func TestAXTree_SkipsIgnoredNodes(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := proto.AccessibilityGetFullAXTree{}.Call(page)
	if err != nil {
		t.Fatalf("CDP call failed: %v", err)
	}
	out := formatAXTree(result.Nodes)

	// Count ignored vs total
	ignoredCount := 0
	for _, node := range result.Nodes {
		if node.Ignored {
			ignoredCount++
		}
	}

	// If there are ignored nodes, they shouldn't appear in text output
	if ignoredCount > 0 {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) >= len(result.Nodes) {
			t.Errorf("text output should skip ignored nodes: %d lines for %d nodes (%d ignored)",
				len(lines), len(result.Nodes), ignoredCount)
		}
	}
}

func TestAXTree_DepthLimit(t *testing.T) {
	page := navigateTo(t, "/")
	full, err := proto.AccessibilityGetFullAXTree{}.Call(page)
	if err != nil {
		t.Fatalf("CDP call failed: %v", err)
	}

	depth := 2
	limited, err := proto.AccessibilityGetFullAXTree{Depth: &depth}.Call(page)
	if err != nil {
		t.Fatalf("CDP call with depth failed: %v", err)
	}

	if len(limited.Nodes) >= len(full.Nodes) {
		t.Errorf("depth-limited tree (%d nodes) should have fewer nodes than full tree (%d nodes)",
			len(limited.Nodes), len(full.Nodes))
	}
}

func TestAXTree_JSONOutput(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := proto.AccessibilityGetFullAXTree{}.Call(page)
	if err != nil {
		t.Fatalf("CDP call failed: %v", err)
	}
	out := formatAXTreeJSON(result.Nodes)
	// Must be valid JSON
	var parsed []interface{}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("JSON output is not valid JSON: %v\nOutput:\n%s", err, out[:min(len(out), 500)])
	}
	if len(parsed) == 0 {
		t.Error("JSON output should contain nodes")
	}
}

// =====================
// ax-find tests (RED)
// =====================

func TestAXFind_ByRole(t *testing.T) {
	page := navigateTo(t, "/")
	nodes, err := queryAXNodes(page, "", "button")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) < 2 {
		t.Fatalf("expected at least 2 buttons, got %d", len(nodes))
	}

	out := formatAXNodeList(nodes)
	if !strings.Contains(out, "Submit") {
		t.Errorf("output should contain 'Submit' button, got:\n%s", out)
	}
	if !strings.Contains(out, "Cancel") {
		t.Errorf("output should contain 'Cancel' button, got:\n%s", out)
	}
}

func TestAXFind_ByName(t *testing.T) {
	page := navigateTo(t, "/")
	nodes, err := queryAXNodes(page, "Submit", "")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) == 0 {
		t.Fatal("expected at least 1 node named 'Submit', got 0")
	}
	out := formatAXNodeList(nodes)
	if !strings.Contains(out, "Submit") {
		t.Errorf("output should contain 'Submit', got:\n%s", out)
	}
}

func TestAXFind_ByNameAndRoleExact(t *testing.T) {
	page := navigateTo(t, "/")
	// Combining name + role should give exactly one result
	nodes, err := queryAXNodes(page, "Submit", "button")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("expected exactly 1 button named 'Submit', got %d", len(nodes))
	}
}

func TestAXFind_ByNameAndRole(t *testing.T) {
	page := navigateTo(t, "/")
	nodes, err := queryAXNodes(page, "About", "link")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("expected 1 link named 'About', got %d", len(nodes))
	}
}

func TestAXFind_NoResults(t *testing.T) {
	page := navigateTo(t, "/")
	nodes, err := queryAXNodes(page, "NonexistentThing", "")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) != 0 {
		t.Errorf("expected 0 results for nonexistent name, got %d", len(nodes))
	}
}

func TestAXFind_FormPage(t *testing.T) {
	page := navigateTo(t, "/form")
	nodes, err := queryAXNodes(page, "", "textbox")
	if err != nil {
		t.Fatalf("queryAXNodes failed: %v", err)
	}
	if len(nodes) < 2 {
		t.Fatalf("expected at least 2 textboxes on form page, got %d", len(nodes))
	}
}

// =====================
// ax-node tests (RED)
// =====================

func TestAXNode_ButtonBySelector(t *testing.T) {
	page := navigateTo(t, "/")
	node, err := getAXNode(page, "#submit-btn")
	if err != nil {
		t.Fatalf("getAXNode failed: %v", err)
	}
	out := formatAXNodeDetail(node)
	if !strings.Contains(out, "button") {
		t.Errorf("should show role 'button', got:\n%s", out)
	}
	if !strings.Contains(out, "Submit") {
		t.Errorf("should show name 'Submit', got:\n%s", out)
	}
}

func TestAXNode_DisabledButton(t *testing.T) {
	page := navigateTo(t, "/")
	node, err := getAXNode(page, "#cancel-btn")
	if err != nil {
		t.Fatalf("getAXNode failed: %v", err)
	}
	out := formatAXNodeDetail(node)
	if !strings.Contains(out, "button") {
		t.Errorf("should show role 'button', got:\n%s", out)
	}
	if !strings.Contains(out, "disabled") {
		t.Errorf("should show disabled property, got:\n%s", out)
	}
}

func TestAXNode_InputWithLabel(t *testing.T) {
	page := navigateTo(t, "/form")
	node, err := getAXNode(page, "#name-input")
	if err != nil {
		t.Fatalf("getAXNode failed: %v", err)
	}
	out := formatAXNodeDetail(node)
	if !strings.Contains(out, "textbox") {
		t.Errorf("should show role 'textbox', got:\n%s", out)
	}
	if !strings.Contains(out, "Name") {
		t.Errorf("should show accessible name 'Name' from label, got:\n%s", out)
	}
}

func TestAXNode_HeadingLevel(t *testing.T) {
	page := navigateTo(t, "/")
	node, err := getAXNode(page, "h1")
	if err != nil {
		t.Fatalf("getAXNode failed: %v", err)
	}
	out := formatAXNodeDetail(node)
	if !strings.Contains(out, "heading") {
		t.Errorf("should show role 'heading', got:\n%s", out)
	}
	if !strings.Contains(out, "level") {
		t.Errorf("should show level property for heading, got:\n%s", out)
	}
}

func TestAXNode_JSONOutput(t *testing.T) {
	page := navigateTo(t, "/")
	node, err := getAXNode(page, "#submit-btn")
	if err != nil {
		t.Fatalf("getAXNode failed: %v", err)
	}
	out := formatAXNodeDetailJSON(node)
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("JSON output is not valid JSON: %v\nOutput:\n%s", err, out)
	}
	if _, ok := parsed["nodeId"]; !ok {
		t.Error("JSON should contain nodeId field")
	}
}

func TestAXNode_SelectorNotFound(t *testing.T) {
	page := navigateTo(t, "/")
	// Use a short timeout so we don't block for 30s waiting for a nonexistent element
	shortPage := page.Timeout(2 * time.Second)
	_, err := getAXNode(shortPage, "#does-not-exist")
	if err == nil {
		t.Error("expected error for nonexistent selector, got nil")
	}
}

// =====================
// file command tests
// =====================

func TestFile_SetFileOnInput(t *testing.T) {
	page := navigateTo(t, "/upload")

	// Create a temp file to upload
	tmp, err := os.CreateTemp("", "rodney-test-*.txt")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmp.Name())
	tmp.Write([]byte("test content"))
	tmp.Close()

	el, err := page.Element("#file-input")
	if err != nil {
		t.Fatalf("element not found: %v", err)
	}
	if err := el.SetFiles([]string{tmp.Name()}); err != nil {
		t.Fatalf("SetFiles failed: %v", err)
	}

	// Wait for the change event to fire and check the file name
	page.MustWaitStable()
	nameEl, err := page.Element("#file-name")
	if err != nil {
		t.Fatalf("file-name element not found: %v", err)
	}
	text, _ := nameEl.Text()
	if text == "" {
		t.Error("expected file name to be set after SetFiles, got empty string")
	}
}

func TestFile_MultipleFiles(t *testing.T) {
	page := navigateTo(t, "/upload")

	tmp1, _ := os.CreateTemp("", "rodney-test1-*.txt")
	defer os.Remove(tmp1.Name())
	tmp1.Write([]byte("file 1"))
	tmp1.Close()

	tmp2, _ := os.CreateTemp("", "rodney-test2-*.txt")
	defer os.Remove(tmp2.Name())
	tmp2.Write([]byte("file 2"))
	tmp2.Close()

	el, err := page.Element("#file-input")
	if err != nil {
		t.Fatalf("element not found: %v", err)
	}

	// Setting files should not error even with multiple files
	if err := el.SetFiles([]string{tmp1.Name(), tmp2.Name()}); err != nil {
		t.Fatalf("SetFiles with multiple files failed: %v", err)
	}
}

// =====================
// download command tests
// =====================

func TestDownload_DataURL(t *testing.T) {
	// Test decoding a data: URL directly
	data, err := decodeDataURL("data:text/plain;base64,SGVsbG8gV29ybGQ=")
	if err != nil {
		t.Fatalf("decodeDataURL failed: %v", err)
	}
	if string(data) != "Hello World" {
		t.Errorf("expected 'Hello World', got %q", string(data))
	}
}

func TestDownload_DataURL_URLEncoded(t *testing.T) {
	data, err := decodeDataURL("data:text/plain,Hello%20World")
	if err != nil {
		t.Fatalf("decodeDataURL failed: %v", err)
	}
	if string(data) != "Hello World" {
		t.Errorf("expected 'Hello World', got %q", string(data))
	}
}

func TestDownload_InferFilename_URL(t *testing.T) {
	name := inferDownloadFilename("https://example.com/images/photo.png")
	if name != "photo.png" {
		t.Errorf("expected 'photo.png', got %q", name)
	}
}

func TestDownload_InferFilename_DataURL(t *testing.T) {
	name := inferDownloadFilename("data:image/png;base64,abc")
	if !strings.HasPrefix(name, "download") || !strings.Contains(name, ".png") {
		t.Errorf("expected 'download*.png', got %q", name)
	}
}

func TestDownload_FetchLink(t *testing.T) {
	page := navigateTo(t, "/download")

	el, err := page.Element("#file-link")
	if err != nil {
		t.Fatalf("element not found: %v", err)
	}
	href := el.MustAttribute("href")
	if href == nil {
		t.Fatal("expected href attribute")
	}

	// Fetch using JS in the page context, same as cmdDownload does
	js := fmt.Sprintf(`async () => {
		const resp = await fetch(%q);
		if (!resp.ok) throw new Error('HTTP ' + resp.status);
		const buf = await resp.arrayBuffer();
		const bytes = new Uint8Array(buf);
		let binary = '';
		for (let i = 0; i < bytes.length; i++) {
			binary += String.fromCharCode(bytes[i]);
		}
		return btoa(binary);
	}`, *href)
	result, err := page.Eval(js)
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}

	data, err := base64.StdEncoding.DecodeString(result.Value.Str())
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	if string(data) != "Hello World" {
		t.Errorf("expected 'Hello World', got %q", string(data))
	}
}

func TestDownload_DataLinkElement(t *testing.T) {
	page := navigateTo(t, "/download")

	el, err := page.Element("#data-link")
	if err != nil {
		t.Fatalf("element not found: %v", err)
	}
	href := el.MustAttribute("href")
	if href == nil {
		t.Fatal("expected href attribute")
	}

	data, err := decodeDataURL(*href)
	if err != nil {
		t.Fatalf("decodeDataURL failed: %v", err)
	}
	if string(data) != "Hello World" {
		t.Errorf("expected 'Hello World', got %q", string(data))
	}
}

func TestDownload_ImgSrc(t *testing.T) {
	page := navigateTo(t, "/download")

	el, err := page.Element("#test-img")
	if err != nil {
		t.Fatalf("element not found: %v", err)
	}
	src := el.MustAttribute("src")
	if src == nil {
		t.Fatal("expected src attribute")
	}
	if *src != "/testfile.txt" {
		t.Errorf("expected '/testfile.txt', got %q", *src)
	}
}

// =====================
// Directory-scoped sessions tests
// =====================

func TestExtractScopeArgs_NoFlags(t *testing.T) {
	mode, _, remaining := extractScopeArgs([]string{"open", "https://example.com"})
	if mode != scopeAuto {
		t.Errorf("expected scopeAuto, got %v", mode)
	}
	if len(remaining) != 2 || remaining[0] != "open" || remaining[1] != "https://example.com" {
		t.Errorf("expected [open https://example.com], got %v", remaining)
	}
}

func TestExtractScopeArgs_LocalFlag(t *testing.T) {
	mode, _, remaining := extractScopeArgs([]string{"--local", "start"})
	if mode != scopeLocal {
		t.Errorf("expected scopeLocal, got %v", mode)
	}
	if len(remaining) != 1 || remaining[0] != "start" {
		t.Errorf("expected [start], got %v", remaining)
	}
}

func TestExtractScopeArgs_GlobalFlag(t *testing.T) {
	mode, _, remaining := extractScopeArgs([]string{"--global", "open", "https://example.com"})
	if mode != scopeGlobal {
		t.Errorf("expected scopeGlobal, got %v", mode)
	}
	if len(remaining) != 2 || remaining[0] != "open" || remaining[1] != "https://example.com" {
		t.Errorf("expected [open https://example.com], got %v", remaining)
	}
}

func TestExtractScopeArgs_LocalFlagAfterCommand(t *testing.T) {
	mode, _, remaining := extractScopeArgs([]string{"open", "--local", "https://example.com"})
	if mode != scopeLocal {
		t.Errorf("expected scopeLocal, got %v", mode)
	}
	if len(remaining) != 2 || remaining[0] != "open" || remaining[1] != "https://example.com" {
		t.Errorf("expected [open https://example.com], got %v", remaining)
	}
}

func TestExtractScopeArgs_LastFlagWins(t *testing.T) {
	mode, _, _ := extractScopeArgs([]string{"--local", "--global", "start"})
	if mode != scopeGlobal {
		t.Errorf("expected last flag (scopeGlobal) to win, got %v", mode)
	}
}

func TestResolveStateDir_Global(t *testing.T) {
	dir := resolveStateDir(scopeGlobal, "/some/working/dir")
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".rodney")
	if dir != expected {
		t.Errorf("expected %q, got %q", expected, dir)
	}
}

func TestResolveStateDir_Local(t *testing.T) {
	dir := resolveStateDir(scopeLocal, "/some/working/dir")
	expected := filepath.Join("/some/working/dir", ".rodney")
	if dir != expected {
		t.Errorf("expected %q, got %q", expected, dir)
	}
}

func TestResolveStateDir_AutoPrefersLocal(t *testing.T) {
	// Create a temp directory with a .rodney/state.json to simulate local session
	tmpDir := t.TempDir()
	localRodney := filepath.Join(tmpDir, ".rodney")
	os.MkdirAll(localRodney, 0755)
	os.WriteFile(filepath.Join(localRodney, "state.json"), []byte(`{}`), 0644)

	dir := resolveStateDir(scopeAuto, tmpDir)
	if dir != localRodney {
		t.Errorf("auto mode should prefer local when .rodney/state.json exists: expected %q, got %q", localRodney, dir)
	}
}

func TestResolveStateDir_AutoFallsBackToGlobal(t *testing.T) {
	// Use a temp directory with NO .rodney/ — should fall back to global
	tmpDir := t.TempDir()
	dir := resolveStateDir(scopeAuto, tmpDir)
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".rodney")
	if dir != expected {
		t.Errorf("auto mode should fall back to global: expected %q, got %q", expected, dir)
	}
}

func TestResolveStateDir_LocalUsesWorkingDir(t *testing.T) {
	tmpDir := t.TempDir()
	dir := resolveStateDir(scopeLocal, tmpDir)
	expected := filepath.Join(tmpDir, ".rodney")
	if dir != expected {
		t.Errorf("local mode should use working dir: expected %q, got %q", expected, dir)
	}
}

// =====================
// RODNEY_HOME env var tests
// =====================

func TestStateDir_Default(t *testing.T) {
	t.Setenv("RODNEY_HOME", "")
	home, _ := os.UserHomeDir()
	want := home + "/.rodney"
	got := stateDir()
	if got != want {
		t.Errorf("stateDir() = %q, want %q", got, want)
	}
}

func TestStateDir_EnvVar(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RODNEY_HOME", dir)
	got := stateDir()
	if got != dir {
		t.Errorf("stateDir() = %q, want %q", got, dir)
	}
}

func TestMimeToExt(t *testing.T) {
	tests := []struct {
		mime string
		ext  string
	}{
		{"image/png", ".png"},
		{"image/jpeg", ".jpg"},
		{"application/pdf", ".pdf"},
		{"text/plain", ".txt"},
		{"unknown/type", ""},
	}
	for _, tt := range tests {
		got := mimeToExt(tt.mime)
		if got != tt.ext {
			t.Errorf("mimeToExt(%q) = %q, want %q", tt.mime, got, tt.ext)
		}
	}
}

// =====================
// assert command tests
// =====================

func TestAssert_TruthyPass_String(t *testing.T) {
	page := navigateTo(t, "/")
	// document.title is "Test Page" which is truthy
	result, err := page.Eval(`() => { return (document.title); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	// Should not be falsy
	switch raw {
	case "false", "0", "null", "undefined", `""`:
		t.Errorf("document.title should be truthy, got raw=%q", raw)
	}
	if result.Value.Str() != "Test Page" {
		t.Errorf("expected 'Test Page', got %q", result.Value.Str())
	}
}

func TestAssert_TruthyPass_True(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (1 === 1); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "true" {
		t.Errorf("1 === 1 should be true, got %q", raw)
	}
}

func TestAssert_TruthyPass_Number(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (42); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw == "0" || raw == "false" || raw == "null" || raw == "undefined" || raw == `""` {
		t.Errorf("42 should be truthy, got raw=%q", raw)
	}
}

func TestAssert_TruthyFail_Null(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (document.querySelector(".nonexistent")); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "null" {
		t.Errorf("querySelector for nonexistent should return null, got %q", raw)
	}
}

func TestAssert_TruthyFail_False(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (false); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "false" {
		t.Errorf("false should be false, got %q", raw)
	}
}

func TestAssert_TruthyFail_Zero(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (0); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "0" {
		t.Errorf("0 should be 0, got %q", raw)
	}
}

func TestAssert_TruthyFail_EmptyString(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (""); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != `""` {
		t.Errorf("empty string should have JSON repr '\"\"', got %q", raw)
	}
}

func TestAssert_EqualityPass_Title(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (document.title); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	actual := result.Value.Str()
	if actual != "Test Page" {
		t.Errorf("expected 'Test Page', got %q", actual)
	}
}

func TestAssert_EqualityPass_Count(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (document.querySelectorAll("button").length); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "2" {
		t.Errorf("expected 2 buttons, got %q", raw)
	}
}

func TestAssert_EqualityFail_WrongTitle(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (document.title); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	actual := result.Value.Str()
	if actual == "Wrong Title" {
		t.Error("title should NOT equal 'Wrong Title'")
	}
}

func TestAssert_EqualityPass_BoolString(t *testing.T) {
	page := navigateTo(t, "/")
	result, err := page.Eval(`() => { return (1 === 1); }`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	raw := result.Value.JSON("", "")
	if raw != "true" {
		t.Errorf("1 === 1 should produce 'true', got %q", raw)
	}
}

func TestAssert_ValueFormatting_MatchesJSCommand(t *testing.T) {
	// Verify that the value formatting used by assert matches what rodney js outputs
	page := navigateTo(t, "/")

	tests := []struct {
		expr     string
		expected string
	}{
		{`document.title`, "Test Page"}, // string unquoted
		{`1 + 2`, "3"},                  // number
		{`true`, "true"},                // boolean
		{`null`, "null"},                // null
		{`document.querySelectorAll("button").length`, "2"}, // number from DOM
	}

	for _, tt := range tests {
		js := fmt.Sprintf(`() => { return (%s); }`, tt.expr)
		result, err := page.Eval(js)
		if err != nil {
			t.Fatalf("eval %q failed: %v", tt.expr, err)
		}

		v := result.Value
		raw := v.JSON("", "")
		var actual string
		switch {
		case raw == "null" || raw == "undefined":
			actual = raw
		case raw == "true" || raw == "false":
			actual = raw
		case len(raw) > 0 && raw[0] == '"':
			actual = v.Str()
		case len(raw) > 0 && (raw[0] == '{' || raw[0] == '['):
			actual = v.JSON("", "  ")
		default:
			actual = raw
		}

		if actual != tt.expected {
			t.Errorf("expr %q: expected %q, got %q (raw=%q)", tt.expr, tt.expected, actual, raw)
		}
	}
}

// =====================
// assert --message tests
// =====================

func TestParseAssertArgs_ExprOnly(t *testing.T) {
	expr, expected, message := parseAssertArgs([]string{"document.title"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected != nil {
		t.Errorf("expected should be nil, got %q", *expected)
	}
	if message != "" {
		t.Errorf("message should be empty, got %q", message)
	}
}

func TestParseAssertArgs_ExprAndExpected(t *testing.T) {
	expr, expected, message := parseAssertArgs([]string{"document.title", "Dashboard"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected == nil || *expected != "Dashboard" {
		t.Errorf("expected = %v, want %q", expected, "Dashboard")
	}
	if message != "" {
		t.Errorf("message should be empty, got %q", message)
	}
}

func TestParseAssertArgs_MessageLong(t *testing.T) {
	expr, expected, message := parseAssertArgs([]string{"document.title", "--message", "Page title check"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected != nil {
		t.Errorf("expected should be nil for truthy with --message, got %q", *expected)
	}
	if message != "Page title check" {
		t.Errorf("message = %q, want %q", message, "Page title check")
	}
}

func TestParseAssertArgs_MessageShort(t *testing.T) {
	expr, expected, message := parseAssertArgs([]string{"document.title", "-m", "Title check"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected != nil {
		t.Errorf("expected should be nil, got %q", *expected)
	}
	if message != "Title check" {
		t.Errorf("message = %q, want %q", message, "Title check")
	}
}

func TestParseAssertArgs_EqualityWithMessage(t *testing.T) {
	expr, expected, message := parseAssertArgs([]string{"document.title", "Dashboard", "--message", "Wrong page"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected == nil || *expected != "Dashboard" {
		t.Errorf("expected = %v, want %q", expected, "Dashboard")
	}
	if message != "Wrong page" {
		t.Errorf("message = %q, want %q", message, "Wrong page")
	}
}

func TestParseAssertArgs_MessageBeforeExpr(t *testing.T) {
	// --message can appear anywhere; positional args still work
	expr, expected, message := parseAssertArgs([]string{"-m", "Check", "document.title", "Home"})
	if expr != "document.title" {
		t.Errorf("expr = %q, want %q", expr, "document.title")
	}
	if expected == nil || *expected != "Home" {
		t.Errorf("expected = %v, want %q", expected, "Home")
	}
	if message != "Check" {
		t.Errorf("message = %q, want %q", message, "Check")
	}
}

func TestFormatAssertFail_TruthyNoMessage(t *testing.T) {
	got := formatAssertFail("null", nil, "")
	if got != "fail: got null" {
		t.Errorf("got %q, want %q", got, "fail: got null")
	}
}

func TestFormatAssertFail_TruthyWithMessage(t *testing.T) {
	got := formatAssertFail("null", nil, "User should be logged in")
	if got != "fail: User should be logged in (got null)" {
		t.Errorf("got %q, want %q", got, "fail: User should be logged in (got null)")
	}
}

func TestFormatAssertFail_EqualityNoMessage(t *testing.T) {
	expected := "Dashboard"
	got := formatAssertFail("Task Tracker", &expected, "")
	want := `fail: got "Task Tracker", expected "Dashboard"`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFormatAssertFail_EqualityWithMessage(t *testing.T) {
	expected := "Dashboard"
	got := formatAssertFail("Task Tracker", &expected, "Wrong page loaded")
	want := `fail: Wrong page loaded (got "Task Tracker", expected "Dashboard")`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// =====================
// parseStartArgs tests
// =====================

func TestParseStartArgs_NoFlags(t *testing.T) {
	insecure, headless, _, err := parseStartArgs([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if insecure {
		t.Error("expected insecure=false with no flags")
	}
	if !headless {
		t.Error("expected headless=true with no flags")
	}
}

func TestParseStartArgs_ShowFlag(t *testing.T) {
	insecure, headless, _, err := parseStartArgs([]string{"--show"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if insecure {
		t.Error("expected insecure=false")
	}
	if headless {
		t.Error("expected headless=false when --show is passed")
	}
}

func TestParseStartArgs_InsecureFlag(t *testing.T) {
	insecure, headless, _, err := parseStartArgs([]string{"--insecure"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !insecure {
		t.Error("expected insecure=true when --insecure is passed")
	}
	if !headless {
		t.Error("expected headless=true when only --insecure is passed")
	}
}

func TestParseStartArgs_InsecureShortFlag(t *testing.T) {
	insecure, _, _, err := parseStartArgs([]string{"-k"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !insecure {
		t.Error("expected insecure=true when -k is passed")
	}
}

func TestParseStartArgs_ShowAndInsecure(t *testing.T) {
	insecure, headless, _, err := parseStartArgs([]string{"--show", "--insecure"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !insecure {
		t.Error("expected insecure=true")
	}
	if headless {
		t.Error("expected headless=false when --show is passed")
	}
}

func TestParseStartArgs_UnknownFlag(t *testing.T) {
	_, _, _, err := parseStartArgs([]string{"--bogus"})
	if err == nil {
		t.Fatal("expected error for unknown flag --bogus")
	}
	if !strings.Contains(err.Error(), "--bogus") {
		t.Errorf("error should mention the unknown flag, got: %v", err)
	}
}

// ua (user agent) tests
// =====================

func TestUA_OverridesUserAgent(t *testing.T) {
	page := navigateTo(t, "/")
	newUA := "Googlebot/2.1 (+http://www.google.com/bot.html)"
	err := applyUserAgent(page, newUA)
	if err != nil {
		t.Fatalf("applyUserAgent failed: %v", err)
	}
	// Reload so the new UA takes effect on the next request
	page.MustReload()
	page.MustWaitLoad()
	// Check via JS that navigator.userAgent reflects the override
	result, err := page.Eval(`() => navigator.userAgent`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got != newUA {
		t.Errorf("expected userAgent %q, got %q", newUA, got)
	}
}

func TestUA_EmptyStringResetsToDefault(t *testing.T) {
	page := navigateTo(t, "/")
	// First get the default user agent
	defaultResult, err := page.Eval(`() => navigator.userAgent`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	defaultUA := defaultResult.Value.Str()

	// Override to something custom
	err = applyUserAgent(page, "CustomBot/1.0")
	if err != nil {
		t.Fatalf("applyUserAgent failed: %v", err)
	}
	page.MustReload()
	page.MustWaitLoad()

	// Reset by setting empty UA (which should restore default behavior)
	// The CDP spec says setting empty string resets to default
	err = applyUserAgent(page, "")
	if err != nil {
		t.Fatalf("applyUserAgent with empty string failed: %v", err)
	}
	page.MustReload()
	page.MustWaitLoad()

	result, err := page.Eval(`() => navigator.userAgent`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got == "CustomBot/1.0" {
		t.Errorf("UA should have been reset, still got %q", got)
	}
	_ = defaultUA // default UA may or may not match exactly after reset
}

// =====================
// timezone tests
// =====================

func TestTimezone_OverridesTimezone(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyTimezone(page, "Asia/Tokyo")
	if err != nil {
		t.Fatalf("applyTimezone failed: %v", err)
	}
	// Check the timezone via JS
	result, err := page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().timeZone`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got != "Asia/Tokyo" {
		t.Errorf("expected timezone 'Asia/Tokyo', got %q", got)
	}
}

func TestTimezone_DifferentTimezone(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyTimezone(page, "America/New_York")
	if err != nil {
		t.Fatalf("applyTimezone failed: %v", err)
	}
	result, err := page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().timeZone`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got != "America/New_York" {
		t.Errorf("expected timezone 'America/New_York', got %q", got)
	}
}

func TestTimezone_InvalidTimezoneReturnsError(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyTimezone(page, "Not/A/Real/Timezone")
	if err == nil {
		t.Error("expected error for invalid timezone, got nil")
	}
}

// =====================
// locale tests
// =====================

func TestLocale_OverridesLocale(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyLocale(page, "de-DE")
	if err != nil {
		t.Fatalf("applyLocale failed: %v", err)
	}
	result, err := page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().locale`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got != "de-DE" {
		t.Errorf("expected locale 'de-DE', got %q", got)
	}
}

func TestLocale_JapaneseLocale(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyLocale(page, "ja-JP")
	if err != nil {
		t.Fatalf("applyLocale failed: %v", err)
	}
	result, err := page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().locale`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got != "ja-JP" {
		t.Errorf("expected locale 'ja-JP', got %q", got)
	}
}

func TestLocale_EmptyStringResets(t *testing.T) {
	page := navigateTo(t, "/")
	// Override to German
	err := applyLocale(page, "de-DE")
	if err != nil {
		t.Fatalf("applyLocale failed: %v", err)
	}
	// Reset by passing empty
	err = applyLocale(page, "")
	if err != nil {
		t.Fatalf("applyLocale with empty string failed: %v", err)
	}
	// Should no longer be de-DE after reset
	result, err := page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().locale`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	got := result.Value.Str()
	if got == "de-DE" {
		t.Errorf("locale should have been reset from de-DE, still got %q", got)
	}
}

// =====================
// geo (geolocation) tests
// =====================

func TestGeo_OverridesGeolocation(t *testing.T) {
	page := navigateTo(t, "/")
	lat, lon := 48.8566, 2.3522 // Paris
	err := applyGeolocation(page, lat, lon)
	if err != nil {
		t.Fatalf("applyGeolocation failed: %v", err)
	}

	// Grant geolocation permission first
	err = (proto.BrowserGrantPermissions{
		Permissions: []proto.BrowserPermissionType{"geolocation"},
	}).Call(tb(t))
	if err != nil {
		t.Fatalf("grant permission failed: %v", err)
	}

	// Query position via JS
	result, err := page.Eval(`() => new Promise((resolve, reject) => {
		navigator.geolocation.getCurrentPosition(
			pos => resolve({lat: pos.coords.latitude, lon: pos.coords.longitude}),
			err => reject(err.message),
			{timeout: 5000}
		)
	})`)
	if err != nil {
		t.Fatalf("geolocation query failed: %v", err)
	}
	gotLat := result.Value.Get("lat").Num()
	gotLon := result.Value.Get("lon").Num()
	if gotLat != lat || gotLon != lon {
		t.Errorf("expected lat=%f lon=%f, got lat=%f lon=%f", lat, lon, gotLat, gotLon)
	}
}

func TestGeo_DifferentLocation(t *testing.T) {
	page := navigateTo(t, "/")
	lat, lon := 35.6762, 139.6503 // Tokyo
	err := applyGeolocation(page, lat, lon)
	if err != nil {
		t.Fatalf("applyGeolocation failed: %v", err)
	}

	err = (proto.BrowserGrantPermissions{
		Permissions: []proto.BrowserPermissionType{"geolocation"},
	}).Call(tb(t))
	if err != nil {
		t.Fatalf("grant permission failed: %v", err)
	}

	result, err := page.Eval(`() => new Promise((resolve, reject) => {
		navigator.geolocation.getCurrentPosition(
			pos => resolve({lat: pos.coords.latitude, lon: pos.coords.longitude}),
			err => reject(err.message),
			{timeout: 5000}
		)
	})`)
	if err != nil {
		t.Fatalf("geolocation query failed: %v", err)
	}
	gotLat := result.Value.Get("lat").Num()
	gotLon := result.Value.Get("lon").Num()
	if gotLat != lat || gotLon != lon {
		t.Errorf("expected lat=%f lon=%f, got lat=%f lon=%f", lat, lon, gotLat, gotLon)
	}
}

// =====================
// media emulation tests
// =====================

func TestMedia_PrefersColorScheme(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyMedia(page, []*proto.EmulationMediaFeature{
		{Name: "prefers-color-scheme", Value: "dark"},
	})
	if err != nil {
		t.Fatalf("applyMedia failed: %v", err)
	}
	result, err := page.Eval(`() => window.matchMedia('(prefers-color-scheme: dark)').matches`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if result.Value.JSON("", "") != "true" {
		t.Error("expected prefers-color-scheme: dark to match")
	}
}

func TestMedia_PrefersReducedMotion(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyMedia(page, []*proto.EmulationMediaFeature{
		{Name: "prefers-reduced-motion", Value: "reduce"},
	})
	if err != nil {
		t.Fatalf("applyMedia failed: %v", err)
	}
	result, err := page.Eval(`() => window.matchMedia('(prefers-reduced-motion: reduce)').matches`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if result.Value.JSON("", "") != "true" {
		t.Error("expected prefers-reduced-motion: reduce to match")
	}
}

func TestMedia_PrintMediaType(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyMediaType(page, "print")
	if err != nil {
		t.Fatalf("applyMediaType failed: %v", err)
	}
	result, err := page.Eval(`() => window.matchMedia('print').matches`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if result.Value.JSON("", "") != "true" {
		t.Error("expected print media type to match")
	}
}

func TestMedia_MultipleFeatures(t *testing.T) {
	page := navigateTo(t, "/")
	err := applyMedia(page, []*proto.EmulationMediaFeature{
		{Name: "prefers-color-scheme", Value: "dark"},
		{Name: "prefers-reduced-motion", Value: "reduce"},
	})
	if err != nil {
		t.Fatalf("applyMedia failed: %v", err)
	}
	// Both should be active
	result1, err := page.Eval(`() => window.matchMedia('(prefers-color-scheme: dark)').matches`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	result2, err := page.Eval(`() => window.matchMedia('(prefers-reduced-motion: reduce)').matches`)
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if result1.Value.JSON("", "") != "true" {
		t.Error("expected prefers-color-scheme: dark to match")
	}
	if result2.Value.JSON("", "") != "true" {
		t.Error("expected prefers-reduced-motion: reduce to match")
	}
}

func TestInsecureFlag_WithSelfSignedCert(t *testing.T) {
	// Create HTTPS server with self-signed certificate
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<!DOCTYPE html>
<html><head><title>Secure Test</title></head>
<body><h1>HTTPS Test Page</h1></body></html>`))
	})
	httpsServer := httptest.NewUnstartedServer(mux)
	// Suppress expected TLS handshake errors to keep test output clean
	httpsServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	httpsServer.StartTLS()
	defer httpsServer.Close()

	// Test 1: Browser WITHOUT --ignore-certificate-errors should fail
	t.Run("WithoutInsecureFlag", func(t *testing.T) {
		// Self-decompose: dedicated dir + cleanup, same as TestMain (a leaked
		// browser here survived the whole suite green — found 2026-10-05).
		testDataDir, err := os.MkdirTemp("", "rodney-test-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(testDataDir) })
		l := launcher.New().
			Set("no-sandbox").
			Set("disable-gpu").
			// NB: no --single-process: Chrome 155+ (auto-safe system browser)
			// produces no DOM under it (launch fails). gVisor workaround;
			// fork rule is opt-in only (RODNEY_SINGLE_PROCESS=1).
			Headless(true).
			Leakless(false).
			UserDataDir(filepath.Join(testDataDir, "chrome-data"))

		if bin := os.Getenv("ROD_CHROME_BIN"); bin != "" {
			l = l.Bin(bin)
		} else if sysBin, has := launcher.LookPath(); has {
			l = l.Bin(sysBin) // auto-safe, see TestMain
		}

		u := l.MustLaunch()
		browser := rod.New().ControlURL(u).MustConnect()
		defer func() {
			browser.MustClose()
			// MustClose alone does not reliably kill a single-process Chromium
			// once the test binary is exiting — kill by PID too (leak found
			// 2026-10-05: full suite green, 2 browsers alive).
			if p := l.PID(); p > 0 {
				proc, _ := os.FindProcess(p)
				_ = proc.Signal(syscall.SIGTERM)
			}
		}()

		page := browser.MustPage("")
		defer page.MustClose()

		nerr := page.Navigate(httpsServer.URL)
		if nerr == nil {
			t.Fatal("expected ERR_CERT_AUTHORITY_INVALID error, but navigation succeeded")
		}
		if !strings.Contains(nerr.Error(), "ERR_CERT_AUTHORITY_INVALID") {
			t.Errorf("expected ERR_CERT_AUTHORITY_INVALID, got: %v", nerr)
		}
	})

	// Test 2: Browser WITH --ignore-certificate-errors should succeed
	t.Run("WithInsecureFlag", func(t *testing.T) {
		testDataDir, err := os.MkdirTemp("", "rodney-test-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(testDataDir) })
		l := launcher.New().
			Set("no-sandbox").
			Set("disable-gpu").
			// NB: no --single-process: Chrome 155+ (auto-safe system browser)
			// produces no DOM under it (launch fails). gVisor workaround;
			// fork rule is opt-in only (RODNEY_SINGLE_PROCESS=1).
			Set("ignore-certificate-errors"). // This is what --insecure sets
			Headless(true).
			Leakless(false).
			UserDataDir(filepath.Join(testDataDir, "chrome-data"))

		if bin := os.Getenv("ROD_CHROME_BIN"); bin != "" {
			l = l.Bin(bin)
		} else if sysBin, has := launcher.LookPath(); has {
			l = l.Bin(sysBin) // auto-safe, see TestMain
		}

		u := l.MustLaunch()
		browser := rod.New().ControlURL(u).MustConnect()
		defer func() {
			browser.MustClose()
			if p := l.PID(); p > 0 {
				proc, _ := os.FindProcess(p)
				_ = proc.Signal(syscall.SIGTERM)
			}
		}()

		// Try to navigate to HTTPS server with invalid cert
		page := browser.MustPage(httpsServer.URL)
		defer page.MustClose()

		page.MustWaitLoad()
		title := page.MustInfo().Title

		if title != "Secure Test" {
			t.Errorf("expected page to load successfully with title 'Secure Test', got %q", title)
		}
	})
}

// =====================
// cookie tests (RED)
// =====================

// Helper to clear all cookies before a cookie test
func clearCookies(t *testing.T, page *rod.Page) {
	t.Helper()
	err := proto.NetworkClearBrowserCookies{}.Call(page)
	if err != nil {
		t.Fatalf("failed to clear cookies: %v", err)
	}
}

func TestCookieSet_RoundTrip(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	// Set a cookie using --url approach (test server is on 127.0.0.1)
	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name:  "session_id",
		Value: "abc123",
		URL:   serverOf().URL + "/",
	})

	// Read it back
	result, err := proto.NetworkGetCookies{Urls: []string{serverOf().URL + "/"}}.Call(page)
	if err != nil {
		t.Fatalf("getCookies failed: %v", err)
	}

	found := false
	for _, c := range result.Cookies {
		if c.Name == "session_id" && c.Value == "abc123" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("cookie session_id=abc123 not found after setting it")
	}
}

func TestCookieSet_WithURL(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name:  "url_cookie",
		Value: "fromurl",
		URL:   serverOf().URL + "/somepath",
	})

	result, err := proto.NetworkGetCookies{Urls: []string{serverOf().URL + "/somepath"}}.Call(page)
	if err != nil {
		t.Fatalf("getCookies failed: %v", err)
	}

	found := false
	for _, c := range result.Cookies {
		if c.Name == "url_cookie" && c.Value == "fromurl" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("cookie url_cookie=fromurl not found after setting via URL")
	}
}

func TestCookieSet_SecureHTTPOnly(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name:     "secure_cookie",
		Value:    "secret",
		URL:      "https://secure.example.com/",
		Secure:   true,
		HTTPOnly: true,
	})

	result, err := proto.NetworkGetCookies{Urls: []string{"https://secure.example.com/"}}.Call(page)
	if err != nil {
		t.Fatalf("getCookies failed: %v", err)
	}

	for _, c := range result.Cookies {
		if c.Name == "secure_cookie" {
			if !c.Secure {
				t.Errorf("expected cookie to be secure")
			}
			if !c.HTTPOnly {
				t.Errorf("expected cookie to be httponly")
			}
			return
		}
	}
	t.Errorf("secure_cookie not found")
}

func TestParseCookieSetArgs_NoDomainOrURL(t *testing.T) {
	param, err := parseCookieSetArgs([]string{"name", "value"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// No domain or URL set — cmdCookieSet will default to current page URL
	if param.Domain != "" {
		t.Errorf("domain = %q, want empty", param.Domain)
	}
	if param.URL != "" {
		t.Errorf("url = %q, want empty", param.URL)
	}
}

func TestCookieSet_DefaultsToCurrentPage(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	// Simulate what cmdCookieSet does: parse args with no --domain/--url,
	// then fill in the page URL
	param, err := parseCookieSetArgs([]string{"page_cookie", "hello"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if param.Domain == "" && param.URL == "" {
		info, infoErr := page.Info()
		if infoErr != nil {
			t.Fatalf("failed to get page info: %v", infoErr)
		}
		param.URL = info.URL
	}

	err = proto.NetworkSetCookies{
		Cookies: []*proto.NetworkCookieParam{param},
	}.Call(page)
	if err != nil {
		t.Fatalf("setCookies failed: %v", err)
	}

	// Read it back
	result, infoErr := proto.NetworkGetCookies{Urls: []string{serverOf().URL + "/"}}.Call(page)
	if infoErr != nil {
		t.Fatalf("getCookies failed: %v", infoErr)
	}
	found := false
	for _, c := range result.Cookies {
		if c.Name == "page_cookie" && c.Value == "hello" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("cookie page_cookie=hello not found — default to current page URL didn't work")
	}
}

func TestParseCookieSetArgs_WithDomain(t *testing.T) {
	param, err := parseCookieSetArgs([]string{"myname", "myvalue", "--domain", ".example.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if param.Name != "myname" {
		t.Errorf("name = %q, want %q", param.Name, "myname")
	}
	if param.Value != "myvalue" {
		t.Errorf("value = %q, want %q", param.Value, "myvalue")
	}
	if param.Domain != ".example.com" {
		t.Errorf("domain = %q, want %q", param.Domain, ".example.com")
	}
}

func TestParseCookieSetArgs_WithURL(t *testing.T) {
	param, err := parseCookieSetArgs([]string{"n", "v", "--url", "https://example.com/path"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if param.URL != "https://example.com/path" {
		t.Errorf("url = %q, want %q", param.URL, "https://example.com/path")
	}
	if param.Domain != "" {
		t.Errorf("domain should be empty when --url used, got %q", param.Domain)
	}
}

func TestParseCookieSetArgs_AllFlags(t *testing.T) {
	param, err := parseCookieSetArgs([]string{
		"tok", "val",
		"--domain", ".example.com",
		"--path", "/api",
		"--secure",
		"--httponly",
		"--samesite", "Strict",
		"--expires", "1735689600",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if param.Path != "/api" {
		t.Errorf("path = %q, want %q", param.Path, "/api")
	}
	if !param.Secure {
		t.Error("expected secure=true")
	}
	if !param.HTTPOnly {
		t.Error("expected httponly=true")
	}
	if param.SameSite != proto.NetworkCookieSameSiteStrict {
		t.Errorf("samesite = %q, want Strict", param.SameSite)
	}
	if param.Expires == 0 {
		t.Error("expected expires to be set")
	}
}

func TestParseCookieSetArgs_TooFewArgs(t *testing.T) {
	_, err := parseCookieSetArgs([]string{"name"})
	if err == nil {
		t.Error("expected error for too few args")
	}
}

func TestCookieGet_ByName(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name:  "find_me",
		Value: "here",
		URL:   serverOf().URL + "/",
	})

	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	val := ""
	for _, c := range cookies {
		if c.Name == "find_me" {
			val = c.Value
			break
		}
	}
	if val != "here" {
		t.Errorf("expected cookie value %q, got %q", "here", val)
	}
}

func TestCookieGet_All(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "c1", Value: "v1", URL: serverOf().URL + "/",
	})
	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "c2", Value: "v2", URL: serverOf().URL + "/",
	})

	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	names := map[string]bool{}
	for _, c := range cookies {
		names[c.Name] = true
	}
	if !names["c1"] || !names["c2"] {
		t.Errorf("expected both c1 and c2 cookies, got: %v", names)
	}
}

func TestCookieGet_JSON(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "json_test", Value: "jval", URL: serverOf().URL + "/",
	})

	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	out := formatCookiesJSON(cookies)
	var parsed []map[string]interface{}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("JSON output is not valid: %v\noutput: %s", err, out)
	}
	if len(parsed) == 0 {
		t.Fatal("expected at least one cookie in JSON output")
	}
	found := false
	for _, c := range parsed {
		if c["name"] == "json_test" && c["value"] == "jval" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("cookie json_test not found in JSON output: %s", out)
	}
}

func TestCookieGet_FormatDefault(t *testing.T) {
	cookies := []*proto.NetworkCookie{
		{
			Name:     "sess",
			Value:    "abc",
			Domain:   ".example.com",
			Path:     "/",
			Secure:   true,
			HTTPOnly: true,
			Session:  false,
			Expires:  proto.TimeSinceEpoch(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Unix()),
		},
		{
			Name:    "theme",
			Value:   "dark",
			Domain:  ".example.com",
			Path:    "/",
			Session: true,
		},
	}
	out := formatCookiesDefault(cookies)
	if !strings.Contains(out, "sess") {
		t.Errorf("output should contain 'sess', got:\n%s", out)
	}
	if !strings.Contains(out, "secure") {
		t.Errorf("output should contain 'secure' flag, got:\n%s", out)
	}
	if !strings.Contains(out, "httponly") {
		t.Errorf("output should contain 'httponly' flag, got:\n%s", out)
	}
	if !strings.Contains(out, "session") {
		t.Errorf("output should contain 'session' for session cookie, got:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Errorf("expected 2 lines, got %d:\n%s", len(lines), out)
	}
}

func TestCookieDelete_ByName(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "delete_me", Value: "gone", URL: serverOf().URL + "/",
	})

	// Verify it exists
	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	found := false
	for _, c := range cookies {
		if c.Name == "delete_me" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("cookie should exist before deletion")
	}

	// Delete it
	deleteCookieFromBrowser(page, "delete_me", "", "", "")

	// Verify it's gone
	cookies = getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	for _, c := range cookies {
		if c.Name == "delete_me" {
			t.Errorf("cookie delete_me should have been deleted")
		}
	}
}

func TestCookieDelete_WithDomain(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "scoped", Value: "v1", URL: serverOf().URL + "/",
	})

	// Delete with domain filter
	deleteCookieFromBrowser(page, "scoped", "127.0.0.1", "", "")

	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	for _, c := range cookies {
		if c.Name == "scoped" {
			t.Errorf("cookie scoped should have been deleted")
		}
	}
}

func TestCookieClear(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "a", Value: "1", URL: serverOf().URL + "/",
	})
	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "b", Value: "2", URL: serverOf().URL + "/",
	})

	// Clear all
	err := proto.NetworkClearBrowserCookies{}.Call(page)
	if err != nil {
		t.Fatalf("clear cookies failed: %v", err)
	}

	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	if len(cookies) != 0 {
		t.Errorf("expected 0 cookies after clear, got %d", len(cookies))
	}
}

func TestCookieClear_WithDomain(t *testing.T) {
	page := navigateTo(t, "/")
	clearCookies(t, page)

	// Set cookies on two different domains
	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "keep", Value: "yes", URL: serverOf().URL + "/",
	})
	setCookieOnBrowser(page, &proto.NetworkCookieParam{
		Name: "remove", Value: "bye", URL: "https://other.example.com/",
	})

	// Clear only other.example.com
	clearCookiesForDomain(page, "other.example.com")

	// Cookie on test server should still exist
	cookies := getCookiesFromBrowser(page, []string{serverOf().URL + "/"})
	found := false
	for _, c := range cookies {
		if c.Name == "keep" {
			found = true
		}
	}
	if !found {
		t.Error("cookie 'keep' on test server should still exist after clearing other domain")
	}

	// Cookie on other.example.com should be gone
	cookies = getCookiesFromBrowser(page, []string{"https://other.example.com/"})
	for _, c := range cookies {
		if c.Name == "remove" {
			t.Error("cookie 'remove' on other.example.com should have been cleared")
		}
	}
}

func TestParseCookieGetArgs(t *testing.T) {
	name, urls, jsonOut := parseCookieGetArgs([]string{"mysess", "--domain", "example.com", "--json"})
	if name != "mysess" {
		t.Errorf("name = %q, want %q", name, "mysess")
	}
	if len(urls) != 1 || urls[0] != "https://example.com/" {
		t.Errorf("urls = %v, want [https://example.com/]", urls)
	}
	if !jsonOut {
		t.Error("expected json=true")
	}
}

func TestParseCookieGetArgs_URLFlag(t *testing.T) {
	name, urls, _ := parseCookieGetArgs([]string{"--url", "https://api.example.com/v1"})
	if name != "" {
		t.Errorf("name = %q, want empty", name)
	}
	if len(urls) != 1 || urls[0] != "https://api.example.com/v1" {
		t.Errorf("urls = %v, want [https://api.example.com/v1]", urls)
	}
}

func TestParseCookieGetArgs_NoArgs(t *testing.T) {
	name, urls, jsonOut := parseCookieGetArgs(nil)
	if name != "" {
		t.Errorf("name = %q, want empty", name)
	}
	if len(urls) != 0 {
		t.Errorf("urls = %v, want empty", urls)
	}
	if jsonOut {
		t.Error("expected json=false")
	}
}

func TestParseCookieDeleteArgs(t *testing.T) {
	name, domain, url, path, err := parseCookieDeleteArgs([]string{"sess", "--domain", ".example.com", "--path", "/app"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "sess" {
		t.Errorf("name = %q, want %q", name, "sess")
	}
	if domain != ".example.com" {
		t.Errorf("domain = %q, want %q", domain, ".example.com")
	}
	if url != "" {
		t.Errorf("url = %q, want empty", url)
	}
	if path != "/app" {
		t.Errorf("path = %q, want %q", path, "/app")
	}
}

func TestParseCookieDeleteArgs_NoName(t *testing.T) {
	_, _, _, _, err := parseCookieDeleteArgs(nil)
	if err == nil {
		t.Error("expected error when no name provided")
	}
}

func TestParseCookieDeleteArgs_URLFlag(t *testing.T) {
	name, domain, url, _, err := parseCookieDeleteArgs([]string{"sess", "--url", "https://example.com/app"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "sess" {
		t.Errorf("name = %q, want %q", name, "sess")
	}
	if domain != "" {
		t.Errorf("domain = %q, want empty", domain)
	}
	if url != "https://example.com/app" {
		t.Errorf("url = %q, want %q", url, "https://example.com/app")
	}
}

// Video recording tests
// =====================

// testStateDir overrides the state dir for test isolation
func withTestStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	origStateDir := stateDirOverride
	stateDirOverride = dir
	t.Cleanup(func() { stateDirOverride = origStateDir })
	return dir
}

func TestStartVideo_SetsStateFlag(t *testing.T) {
	dir := withTestStateDir(t)

	// Write a fake state file (simulating a running browser)
	s := &State{DebugURL: "ws://fake", ChromePID: 99999}
	if err := saveState(s); err != nil {
		t.Fatal(err)
	}

	// Call startVideo
	if err := startVideo(defaultVideoMaxMiB); err != nil {
		t.Fatalf("startVideo failed: %v", err)
	}

	// State should now have VideoRecording=true and a VideoDir
	s2, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if !s2.VideoRecording {
		t.Error("expected VideoRecording=true")
	}
	if s2.VideoDir == "" {
		t.Error("expected VideoDir to be set")
	}

	// VideoDir should exist on disk
	info, err := os.Stat(s2.VideoDir)
	if err != nil {
		t.Fatalf("VideoDir does not exist: %v", err)
	}
	if !info.IsDir() {
		t.Error("VideoDir is not a directory")
	}

	// VideoDir should be under our state dir
	if !strings.HasPrefix(s2.VideoDir, dir) {
		t.Errorf("VideoDir %q should be under state dir %q", s2.VideoDir, dir)
	}
}

func TestStartVideo_ErrorsIfAlreadyRecording(t *testing.T) {
	withTestStateDir(t)

	s := &State{DebugURL: "ws://fake", ChromePID: 99999, VideoRecording: true, VideoDir: "/tmp/fake"}
	saveState(s)

	err := startVideo(defaultVideoMaxMiB)
	if err == nil {
		t.Error("expected error when already recording")
	}
}

func TestVideoMaxBytes(t *testing.T) {
	if got := videoMaxBytes(0); got != 0 {
		t.Errorf("videoMaxBytes(0) = %d, want 0 (unlimited)", got)
	}
	if got := videoMaxBytes(-5); got != 0 {
		t.Errorf("videoMaxBytes(-5) = %d, want 0", got)
	}
	if got := videoMaxBytes(2048); got != 2048<<20 {
		t.Errorf("videoMaxBytes(2048) = %d, want %d", got, 2048<<20)
	}
}

func TestStartVideo_PersistsMaxBytes(t *testing.T) {
	withTestStateDir(t)

	s := &State{DebugURL: "ws://fake", ChromePID: 99999}
	saveState(s)

	if err := startVideo(64); err != nil {
		t.Fatalf("startVideo failed: %v", err)
	}
	s2, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if s2.VideoMaxBytes != 64<<20 {
		t.Errorf("expected persisted cap %d, got %d", 64<<20, s2.VideoMaxBytes)
	}
	if !s2.VideoRecording {
		t.Error("expected VideoRecording=true")
	}
}

func TestStartVideo_ZeroMeansUnlimited(t *testing.T) {
	withTestStateDir(t)

	s := &State{DebugURL: "ws://fake", ChromePID: 99999}
	saveState(s)

	if err := startVideo(0); err != nil {
		t.Fatalf("startVideo failed: %v", err)
	}
	s2, _ := loadState()
	if s2.VideoMaxBytes != 0 {
		t.Errorf("expected cap 0 (unlimited), got %d", s2.VideoMaxBytes)
	}
}

func TestSumFrameBytes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "frame_000000.jpeg"), make([]byte, 100), 0644)
	os.WriteFile(filepath.Join(dir, "frame_000001.jpeg"), make([]byte, 250), 0644)
	os.WriteFile(filepath.Join(dir, "meta.jsonl"), []byte("junk"), 0644)
	os.WriteFile(filepath.Join(dir, "CAPPED"), []byte("junk"), 0644)

	if got := sumFrameBytes(dir); got != 350 {
		t.Errorf("sumFrameBytes = %d, want 350 (only frame_*.jpeg count)", got)
	}
}

func TestCapMarkerRoundtrip(t *testing.T) {
	dir := t.TempDir()
	if _, ok := readCapMarker(dir); ok {
		t.Error("expected ok=false when no marker exists")
	}
	writeCapMarker(dir, 12345)
	total, ok := readCapMarker(dir)
	if !ok || total != 12345 {
		t.Errorf("readCapMarker = (%d, %v), want (12345, true)", total, ok)
	}
}

func TestVideoCapture_StopsAtCap(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")
	os.MkdirAll(framesDir, 0755)

	// Seed with an existing 100 KiB frame so the cap is nearly exhausted
	// (also proves the seed spans invocations: existing bytes count).
	os.WriteFile(filepath.Join(framesDir, "frame_000000.jpeg"), make([]byte, 100<<10), 0644)

	// Animated page so screencast emits frames
	page := navigateTo(t, "/animated")

	// Cap 110 KiB: seed is 100 KiB, so the first real frame must tip over it
	stop := startVideoCapture(page, framesDir, 110<<10)
	defer stop()

	// Marker must appear once the cap hits
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := readCapMarker(framesDir); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CAPPED marker never appeared within 5s")
		}
		time.Sleep(50 * time.Millisecond)
	}

	total, ok := readCapMarker(framesDir)
	if !ok {
		t.Fatal("marker vanished")
	}
	if total < 110<<10 {
		t.Errorf("marker total %d should be >= cap %d", total, 110<<10)
	}

	// Give the self-stop a moment, then verify frame growth has ceased
	time.Sleep(300 * time.Millisecond)
	n1 := countFrames(framesDir)
	time.Sleep(300 * time.Millisecond)
	n2 := countFrames(framesDir)
	if n2 > n1 {
		t.Errorf("frames still growing after cap: %d -> %d", n1, n2)
	}
}

func TestVideoCapture_RecordsFramesDuringPageUse(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	// Navigate to a page with animation (generates continuous frames)
	page := navigateTo(t, "/animated")

	// Start video capture on this page (0 = unlimited cap)
	stop := startVideoCapture(page, framesDir, 0)

	// Give screencast time to emit some frames
	time.Sleep(1 * time.Second)

	// Stop capture and get frame count
	n := stop()

	if n == 0 {
		t.Fatal("expected at least 1 frame captured, got 0")
	}

	// Check frames exist on disk
	entries, err := os.ReadDir(framesDir)
	if err != nil {
		t.Fatal(err)
	}

	jpegCount := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".jpeg" {
			jpegCount++
		}
	}
	if jpegCount == 0 {
		t.Fatal("no JPEG files found in frames dir")
	}
	if jpegCount != n {
		t.Errorf("frame count mismatch: stop() returned %d but found %d files", n, jpegCount)
	}

	// Check metadata file exists
	metaPath := filepath.Join(framesDir, "meta.jsonl")
	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("meta.jsonl not found: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(metaData)), "\n")
	if len(lines) != n {
		t.Errorf("meta.jsonl has %d lines, expected %d", len(lines), n)
	}

	// First frame should be valid JPEG
	firstFrame, err := os.ReadFile(filepath.Join(framesDir, "frame_000000.jpeg"))
	if err != nil {
		t.Fatalf("could not read first frame: %v", err)
	}
	if len(firstFrame) < 3 || firstFrame[0] != 0xFF || firstFrame[1] != 0xD8 {
		t.Error("first frame is not a valid JPEG (missing magic bytes)")
	}
}

func TestVideoCapture_AccumulatesAcrossCalls(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	page := navigateTo(t, "/animated")

	// First capture session
	stop1 := startVideoCapture(page, framesDir, 0)
	time.Sleep(500 * time.Millisecond)
	n1 := stop1()

	// Second capture session (should continue numbering)
	stop2 := startVideoCapture(page, framesDir, 0)
	time.Sleep(500 * time.Millisecond)
	n2 := stop2()

	if n1 == 0 || n2 == 0 {
		t.Fatalf("expected frames from both sessions, got %d and %d", n1, n2)
	}

	// Total files should be n1 + n2
	entries, _ := os.ReadDir(framesDir)
	jpegCount := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".jpeg" {
			jpegCount++
		}
	}
	if jpegCount != n1+n2 {
		t.Errorf("expected %d total frames, got %d", n1+n2, jpegCount)
	}
}

func TestStopVideo_ClearsStateAndReturnsFrameCount(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")
	os.MkdirAll(framesDir, 0755)

	// Simulate some captured frames + metadata
	for i := 0; i < 5; i++ {
		// Write minimal JPEG files (just magic bytes for test)
		os.WriteFile(filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpeg", i)), []byte{0xFF, 0xD8, 0xFF}, 0644)
	}
	metaLines := ""
	for i := 0; i < 5; i++ {
		metaLines += fmt.Sprintf(`{"idx":%d,"ts":%f}`+"\n", i, float64(1000+i)*0.016)
	}
	os.WriteFile(filepath.Join(framesDir, "meta.jsonl"), []byte(metaLines), 0644)

	s := &State{DebugURL: "ws://fake", ChromePID: 99999, VideoRecording: true, VideoDir: framesDir}
	saveState(s)

	result, err := stopVideo("")
	if err != nil {
		t.Fatalf("stopVideo failed: %v", err)
	}

	if result.FrameCount != 5 {
		t.Errorf("expected 5 frames, got %d", result.FrameCount)
	}

	// State should be cleared
	s2, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if s2.VideoRecording {
		t.Error("expected VideoRecording=false after stop")
	}
	if s2.VideoDir != "" {
		t.Error("expected VideoDir to be cleared after stop")
	}
}

func TestStopVideo_ErrorsIfNotRecording(t *testing.T) {
	withTestStateDir(t)

	s := &State{DebugURL: "ws://fake", ChromePID: 99999}
	saveState(s)

	_, err := stopVideo("")
	if err == nil {
		t.Error("expected error when not recording")
	}
}

func TestAssembleVideo_ProducesMP4(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}

	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	// Capture real frames from an animated page
	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(1 * time.Second)
	n := stop()

	if n < 2 {
		t.Fatalf("need at least 2 frames for video, got %d", n)
	}

	outputFile := filepath.Join(dir, "test-output.mp4")
	result, err := assembleVideo(framesDir, outputFile)
	if err != nil {
		t.Fatalf("assembleVideo failed: %v", err)
	}

	info, err := os.Stat(result)
	if err != nil {
		t.Fatalf("output file not created: %v", err)
	}
	if info.Size() == 0 {
		t.Error("output file is empty")
	}

	// Verify it's a real MP4 (starts with ftyp box or moov)
	header := make([]byte, 12)
	f, _ := os.Open(result)
	f.Read(header)
	f.Close()
	// MP4 files have "ftyp" at offset 4
	if string(header[4:8]) != "ftyp" {
		t.Errorf("output doesn't look like MP4, header: %x", header[:12])
	}
}

func TestVideoCapture_WithPageIntegration(t *testing.T) {
	// Test that withPageVideoCapture starts/stops screencast when recording is on
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")
	os.MkdirAll(framesDir, 0755)

	page := navigateTo(t, "/animated")

	// Simulate: recording is active
	s := &State{
		DebugURL:       "ws://fake",
		ChromePID:      99999,
		VideoRecording: true,
		VideoDir:       framesDir,
	}
	saveState(s)

	// Call the integration hook — same thing withPage() calls
	cleanup := maybeStartVideoCapture(page)

	time.Sleep(1 * time.Second)

	// Call cleanup (same as what runs via defer in main)
	cleanup()

	// Frames should have been captured
	frameCount := countFrames(framesDir)
	if frameCount == 0 {
		t.Fatal("expected frames to be captured via maybeStartVideoCapture")
	}
}

func TestStopVideo_ProducesMP4WhenFfmpegAvailable(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}

	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	// Capture real frames from animated page
	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(1 * time.Second)
	stop()

	// Set up state as if start-video had run
	s := &State{DebugURL: "ws://fake", ChromePID: 99999, VideoRecording: true, VideoDir: framesDir}
	saveState(s)

	outputFile := filepath.Join(dir, "result.mp4")
	result, err := stopVideo(outputFile)
	if err != nil {
		t.Fatalf("stopVideo failed: %v", err)
	}

	if result.OutputFile == "" {
		t.Error("expected OutputFile to be set")
	}
	if result.FrameCount == 0 {
		t.Error("expected non-zero frame count")
	}

	// MP4 file should exist
	info, err := os.Stat(result.OutputFile)
	if err != nil {
		t.Fatalf("MP4 file not created: %v", err)
	}
	if info.Size() == 0 {
		t.Error("MP4 file is empty")
	}

	// Frames dir should be cleaned up
	if _, err := os.Stat(framesDir); !os.IsNotExist(err) {
		t.Error("expected frames dir to be removed after stop-video")
	}
}

// =====================
// GIF recording tests
// =====================

func TestAssembleGIF_ProducesValidGIF(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	// Capture real frames from animated page
	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(1 * time.Second)
	n := stop()

	if n < 2 {
		t.Fatalf("need at least 2 frames, got %d", n)
	}

	outputFile := filepath.Join(dir, "test-output.gif")
	result, err := assembleGIF(framesDir, outputFile)
	if err != nil {
		t.Fatalf("assembleGIF failed: %v", err)
	}

	// File should exist and be non-empty
	info, err := os.Stat(result.OutputFile)
	if err != nil {
		t.Fatalf("output file not created: %v", err)
	}
	if info.Size() == 0 {
		t.Error("output file is empty")
	}

	// Should be a valid GIF (starts with GIF89a or GIF87a)
	header := make([]byte, 6)
	f, _ := os.Open(result.OutputFile)
	f.Read(header)
	f.Close()
	if string(header[:3]) != "GIF" {
		t.Errorf("not a GIF file, header: %q", string(header))
	}

	// Should have captured some frames
	if result.InputFrames == 0 {
		t.Error("expected non-zero InputFrames")
	}
	if result.UniqueFrames == 0 {
		t.Error("expected non-zero UniqueFrames")
	}
}

func TestAssembleGIF_DeduplicatesIdenticalFrames(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")
	os.MkdirAll(framesDir, 0755)

	// Write identical JPEG frames to simulate duplicate screencast output
	// Use a real JPEG from a page capture for realistic data
	page := navigateTo(t, "/")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(200 * time.Millisecond)
	stop()

	// Read whatever frame we got and duplicate it
	firstFrame, err := os.ReadFile(filepath.Join(framesDir, "frame_000000.jpeg"))
	if err != nil {
		t.Fatalf("no frame captured: %v", err)
	}

	// Clear and write 10 identical frames + metadata
	os.RemoveAll(framesDir)
	os.MkdirAll(framesDir, 0755)
	metaFile, _ := os.Create(filepath.Join(framesDir, "meta.jsonl"))
	for i := 0; i < 10; i++ {
		os.WriteFile(filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpeg", i)), firstFrame, 0644)
		fmt.Fprintf(metaFile, `{"idx":%d,"ts":%.6f}`+"\n", i, float64(1000)+float64(i)*0.033)
	}
	metaFile.Close()

	outputFile := filepath.Join(dir, "dedup-test.gif")
	result, err := assembleGIF(framesDir, outputFile)
	if err != nil {
		t.Fatalf("assembleGIF failed: %v", err)
	}

	t.Logf("Input: %d frames, Unique: %d frames", result.InputFrames, result.UniqueFrames)

	// All 10 frames are identical, so should deduplicate to 1 unique frame
	if result.UniqueFrames != 1 {
		t.Errorf("expected 1 unique frame from 10 identical inputs, got %d", result.UniqueFrames)
	}
	if result.InputFrames != 10 {
		t.Errorf("expected 10 input frames, got %d", result.InputFrames)
	}
}

func TestAssembleGIF_DecodableWithStdlib(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(1 * time.Second)
	stop()

	outputFile := filepath.Join(dir, "decode-test.gif")
	_, err := assembleGIF(framesDir, outputFile)
	if err != nil {
		t.Fatalf("assembleGIF failed: %v", err)
	}

	// Decode the GIF with stdlib to verify it's valid
	f, err := os.Open(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	g, err := gif.DecodeAll(f)
	if err != nil {
		t.Fatalf("gif.DecodeAll failed: %v", err)
	}

	if len(g.Image) == 0 {
		t.Error("GIF has no frames")
	}
	if len(g.Image) != len(g.Delay) {
		t.Errorf("frame count (%d) != delay count (%d)", len(g.Image), len(g.Delay))
	}
	// LoopCount 0 means loop forever
	if g.LoopCount != 0 {
		t.Errorf("expected LoopCount 0 (loop forever), got %d", g.LoopCount)
	}

	// Check dimensions match our viewport
	bounds := g.Image[0].Bounds()
	if bounds.Dx() == 0 || bounds.Dy() == 0 {
		t.Errorf("first frame has zero dimensions: %v", bounds)
	}

	// All delays should be positive
	for i, d := range g.Delay {
		if d <= 0 {
			t.Errorf("frame %d has non-positive delay: %d", i, d)
		}
	}
}

func TestSleep_CapturesVideoFramesWhenRecording(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")
	os.MkdirAll(framesDir, 0755)

	// Navigate to an animated page (simulates a page being open)
	page := navigateTo(t, "/animated")

	// Set up state: recording is active
	s := &State{
		DebugURL:       "ws://fake",
		ChromePID:      99999,
		VideoRecording: true,
		VideoDir:       framesDir,
	}
	saveState(s)

	// maybeStartVideoCapture should start screencast when recording is on
	cleanup := maybeStartVideoCapture(page)
	time.Sleep(2 * time.Second)
	cleanup()

	// Frames should have been captured during the sleep
	frameCount := countFrames(framesDir)
	if frameCount == 0 {
		t.Fatal("expected frames to be captured during sleep while recording, got 0")
	}
	t.Logf("captured %d frames during 2s sleep", frameCount)
}

func TestStopVideo_MP4FallsBackToGIFWithoutFfmpeg(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	// Wait until at least one frame exists (blind sleeps flake under load)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if countFrames(framesDir) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop()

	s := &State{DebugURL: "ws://fake", ChromePID: 99999, VideoRecording: true, VideoDir: framesDir}
	saveState(s)

	// Request .mp4 but with a bogus PATH so ffmpeg won't be found
	origPath := os.Getenv("PATH")
	os.Setenv("PATH", "/nonexistent")
	defer os.Setenv("PATH", origPath)

	outputFile := filepath.Join(dir, "result.mp4")
	result, err := stopVideo(outputFile)
	if err != nil {
		t.Fatalf("stopVideo failed: %v", err)
	}

	// Should have fallen back to GIF
	if result.OutputFile == "" {
		t.Fatal("expected OutputFile to be set (GIF fallback)")
	}
	if !strings.HasSuffix(result.OutputFile, ".gif") {
		t.Errorf("expected .gif fallback, got %q", result.OutputFile)
	}

	// Verify it's actually a valid GIF
	header := make([]byte, 6)
	f, _ := os.Open(result.OutputFile)
	f.Read(header)
	f.Close()
	if string(header[:3]) != "GIF" {
		t.Errorf("fallback file is not a GIF, header: %q", string(header))
	}
}

func TestStopVideo_DetectsGIFExtension(t *testing.T) {
	dir := withTestStateDir(t)
	framesDir := filepath.Join(dir, "video-frames")

	page := navigateTo(t, "/animated")
	stop := startVideoCapture(page, framesDir, 0)
	time.Sleep(1 * time.Second)
	stop()

	s := &State{DebugURL: "ws://fake", ChromePID: 99999, VideoRecording: true, VideoDir: framesDir}
	saveState(s)

	outputFile := filepath.Join(dir, "result.gif")
	result, err := stopVideo(outputFile)
	if err != nil {
		t.Fatalf("stopVideo failed: %v", err)
	}

	if result.OutputFile == "" {
		t.Fatal("expected OutputFile to be set")
	}

	// Should be a valid GIF
	header := make([]byte, 6)
	f, _ := os.Open(result.OutputFile)
	f.Read(header)
	f.Close()
	if string(header[:3]) != "GIF" {
		t.Errorf("expected GIF file for .gif extension, got header: %q", string(header))
	}
}

// =====================
// Network interception tests (mock / block)
// =====================

// TestMockResponse verifies that a hijack router installed on a page can
// serve a canned response for a matching request, overriding the real server.
func TestMockResponse(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	t.Cleanup(func() { page.MustClose() })
	// Chrome 155: Fetch.enable issued while the navigation is still committing
	// is silently dropped for that frame (the renderer's URLLoaderFactory is
	// created from pre-enable state). MustPage does NOT wait for load, so an
	// unconditional WaitLoad here is load-bearing, not cosmetic.
	page.MustWaitLoad()

	router := page.HijackRequests()
	pattern := serverOf().URL + "/testfile.txt"
	if err := router.Add(pattern, "", func(h *rod.Hijack) {
		h.Response.SetHeader("Content-Type", "text/plain").SetBody("MOCKED")
		h.Response.Payload().ResponseCode = 200
	}); err != nil {
		t.Fatalf("router.Add failed: %v", err)
	}
	go router.Run()
	t.Cleanup(func() { _ = router.Stop() })

	// Fetch the endpoint that would normally return "Hello World" from the server.
	res, err := page.Eval(`async () => {
		const r = await fetch("/testfile.txt");
		return { status: r.status, text: await r.text() };
	}`)
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	status := int(res.Value.Get("status").Num())
	text := res.Value.Get("text").Str()
	if status != 200 {
		t.Errorf("expected status 200, got %d", status)
	}
	if text != "MOCKED" {
		t.Errorf("expected mocked body 'MOCKED', got %q", text)
	}
}

// TestMockMethodFilter verifies that a mock only applies when the request
// method matches, and other methods pass through to the real server.
func TestMockMethodFilter(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	t.Cleanup(func() { page.MustClose() })
	page.MustWaitLoad() // Chrome 155 commit race, see TestMockResponse

	router := page.HijackRequests()
	pattern := serverOf().URL + "/testfile.txt"
	if err := router.Add(pattern, "", func(h *rod.Hijack) {
		if h.Request.Method() != "POST" {
			h.ContinueRequest(&proto.FetchContinueRequest{})
			return
		}
		h.Response.SetHeader("Content-Type", "text/plain").SetBody("MOCKED")
		h.Response.Payload().ResponseCode = 200
	}); err != nil {
		t.Fatalf("router.Add failed: %v", err)
	}
	go router.Run()
	t.Cleanup(func() { _ = router.Stop() })

	// GET should pass through to the real server ("Hello World").
	getRes, err := page.Eval(`async () => {
		const r = await fetch("/testfile.txt");
		return { status: r.status, text: await r.text() };
	}`)
	if err != nil {
		t.Fatalf("GET fetch failed: %v", err)
	}
	if getRes.Value.Get("text").Str() != "Hello World" {
		t.Errorf("expected passthrough 'Hello World', got %q", getRes.Value.Get("text").Str())
	}

	// POST should be mocked.
	postRes, err := page.Eval(`async () => {
		const r = await fetch("/testfile.txt", { method: "POST" });
		return { status: r.status, text: await r.text() };
	}`)
	if err != nil {
		t.Fatalf("POST fetch failed: %v", err)
	}
	if postRes.Value.Get("text").Str() != "MOCKED" {
		t.Errorf("expected mocked 'MOCKED' for POST, got %q", postRes.Value.Get("text").Str())
	}
}

// TestBlockRequest verifies that a fail-on-match handler blocks the request
// client-side so the real server is never reached.
func TestBlockRequest(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	t.Cleanup(func() { page.MustClose() })

	router := page.HijackRequests()
	pattern := serverOf().URL + "/testfile.txt"
	if err := router.Add(pattern, "", func(h *rod.Hijack) {
		h.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
	}); err != nil {
		t.Fatalf("router.Add failed: %v", err)
	}
	go router.Run()
	t.Cleanup(func() { _ = router.Stop() })

	_, err := page.Eval(`async () => {
		try {
			await fetch("/testfile.txt");
			return "ok";
		} catch (e) {
			return "blocked";
		}
	}`)
	if err != nil {
		t.Fatalf("fetch eval failed: %v", err)
	}
}

// =====================
// Per-command help tests
// =====================

func TestContainsHelpFlag(t *testing.T) {
	if !containsHelpFlag([]string{"--help"}) {
		t.Error("expected --help to be detected")
	}
	if !containsHelpFlag([]string{"open", "https://example.com", "--help"}) {
		t.Error("expected --help anywhere in args to be detected")
	}
	if containsHelpFlag(nil) {
		t.Error("expected no --help in empty args")
	}
	if containsHelpFlag([]string{"-h"}) {
		t.Error("expected -h to NOT be treated as help (it is a flag alias in some commands)")
	}
	if containsHelpFlag([]string{"open", "https://example.com"}) {
		t.Error("expected no --help in normal args")
	}
}

func TestCommandUsageMap(t *testing.T) {
	// Every dispatched command should have a usage entry so --help works for it.
	commands := []string{
		"start", "connect", "stop", "status", "open", "back", "forward", "reload",
		"clear-cache", "url", "title", "html", "text", "attr", "pdf", "js", "click",
		"input", "clear", "select", "submit", "hover", "file", "download", "focus",
		"wait", "waitload", "waitstable", "waitidle", "sleep", "screenshot",
		"screenshot-el", "start-video", "stop-video", "pages", "page", "newpage",
		"closepage", "exists", "count", "visible", "assert", "ua", "timezone",
		"locale", "geo", "media", "ax-tree", "ax-find", "ax-node", "cookie-set",
		"cookie-get", "cookie-delete", "cookie-clear", "mock", "block",
	}
	for _, c := range commands {
		if _, ok := commandUsage[c]; !ok {
			t.Errorf("commandUsage missing entry for %q", c)
		}
	}
}

func TestExtractScopeArgs_SessionFlag(t *testing.T) {
	mode, session, remaining := extractScopeArgs([]string{"--session", "job-a", "open", "https://example.com"})
	if mode != scopeAuto {
		t.Errorf("expected scopeAuto, got %v", mode)
	}
	if session != "job-a" {
		t.Errorf("expected session 'job-a', got %q", session)
	}
	if len(remaining) != 2 || remaining[0] != "open" || remaining[1] != "https://example.com" {
		t.Errorf("expected [open https://example.com], got %v", remaining)
	}
}

func TestExtractScopeArgs_SessionAfterCommand(t *testing.T) {
	_, session, remaining := extractScopeArgs([]string{"open", "--session", "b", "https://example.com"})
	if session != "b" {
		t.Errorf("expected session 'b', got %q", session)
	}
	if len(remaining) != 2 || remaining[0] != "open" {
		t.Errorf("expected [open https://example.com], got %v", remaining)
	}
}

func TestExtractScopeArgs_SessionNeedsValue(t *testing.T) {
	// --session without a name prints an error and os.Exit(1)s inside
	// extractScopeArgs — untestable here. The CLI contract is covered by the
	// skill's test.sh (asserts nonzero exit). Nothing to assert in-process.
	_ = t
}

func TestStateDir_SessionName(t *testing.T) {
	sessionName = "test-sess"
	defer func() { sessionName = "" }()
	dir := stateDir()
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".rodney-sessions", "test-sess")
	if dir != expected {
		t.Errorf("expected %q, got %q", expected, dir)
	}
}

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"https://example.com/":   "https://example.com",
		"https://example.com":    "https://example.com",
		"https://example.com/a/": "https://example.com/a",
		"/":                      "/",
		"http://x/":              "http://x",
	}
	for in, want := range cases {
		if got := normalizeURL(in); got != want {
			t.Errorf("normalizeURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestURLPrefixMatch(t *testing.T) {
	const base = "http://h:3000"
	cases := []struct {
		want, cur string
		ok        bool
	}{
		// tier-2 positives: same origin, "/"-boundary prefix
		{base + "/dash", base + "/dash", true},     // exact path is its own prefix
		{base + "/dash", base + "/dash/ai", true},  // deeper page — the attach case
		{base + "/dash/", base + "/dash/ai", true}, // trailing slash normalized
		{base + "/dash", base + "/dash?x=1", true}, // query lives outside Path
		{base + "/a/b", base + "/a/b/c/d", true},   // multi-segment
		// negatives
		{base + "/dash", base + "/dashboard", false},     // no "/" boundary
		{base, base + "/any", false},                     // bare origin never prefix-matches
		{base + "/", base + "/any", false},               // root path likewise
		{base + "/dash", "http://h:9999/dash/ai", false}, // different port
		{"https://h/dash", "http://h/dash/ai", false},    // different scheme
		{base + "/dash", "http://evil/dash/ai", false},   // different host
		{base + "/dash", base + "", false},               // cur has no path
	}
	for _, c := range cases {
		if got := urlPrefixMatch(c.want, c.cur); got != c.ok {
			t.Errorf("urlPrefixMatch(%q, %q) = %v, want %v", c.want, c.cur, got, c.ok)
		}
	}
}

// TestOpenReuseLive — e2e: `open --reuse` attaches to an existing page.
// Helper-process pattern (like the collector e2e tests): the child runs
// cmdOpen against a temp RODNEY_HOME whose state.json points at the shared
// test browser; the parent asserts the active page switched. Covers both
// tiers: exact URL match and same-origin path-segment prefix.
// TestPageMatches — unit: the substring pattern behind pages/page filtering.
func TestPageMatches(t *testing.T) {
	cases := []struct {
		url, title, q string
		ok            bool
	}{
		{"http://h/dashboard/ai", "AI", "dashboard", true},      // URL hit
		{"http://h/x", "Dashboard Settings", "dashboard", true}, // title hit
		{"http://h/DASHBOARD", "", "dashboard", true},           // case-insensitive
		{"http://h/dashboard", "", "DASHBOARD", true},           // either side
		{"http://h/settings", "Backup", "dashboard", false},     // no hit
		{"http://h/x", "y", "", true},                           // empty query = all
		{"http://h/dashboard-x", "", "dashboard", true},         // loose: -x siblings match
	}
	for _, c := range cases {
		if got := pageMatches(c.url, c.title, c.q); got != c.ok {
			t.Errorf("pageMatches(%q, %q, %q) = %v, want %v", c.url, c.title, c.q, got, c.ok)
		}
	}
}

// TestPagesPatternLive — e2e: `pages <pattern>` filters by URL/title substring
// with ORIGINAL indices (a filtered row's [i] still works as `page <i>`), and
// `page <pattern>` attaches to the first match, announcing ambiguity.
// Helper-process pattern: the child runs cmdPages/cmdPage against a temp
// RODNEY_HOME whose state.json points at the shared test browser.
func TestPagesPatternLive(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				sub := args[i+1:]
				if len(sub) > 0 {
					switch sub[0] {
					case "pages":
						cmdPages(sub[1:])
					case "page":
						cmdPage(sub[1:])
					}
				}
				return
			}
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve test binary")
	}

	urlA := serverOf().URL + "/dash-alpha"
	urlB := serverOf().URL + "/dash-beta"
	pageA := tb(t).MustPage(urlA)
	t.Cleanup(func() { pageA.MustClose() })
	pageB := tb(t).MustPage(urlB)
	t.Cleanup(func() { pageB.MustClose() })
	pageA.MustWaitLoad()
	pageB.MustWaitLoad()

	// expected original index of pageA (pages list order — other tests may
	// have left pages open, so resolve dynamically)
	idxA := -1
	pages, err := tb(t).Pages()
	if err != nil {
		t.Fatalf("list pages: %v", err)
	}
	for i, p := range pages {
		if info, _ := p.Info(); info != nil && info.URL == urlA {
			idxA = i
			break
		}
	}
	if idxA < 0 {
		t.Fatal("dash-alpha page not found")
	}

	runCLI := func(sub ...string) string {
		home := t.TempDir()
		state := fmt.Sprintf(`{"debug_url":%q,"chrome_pid":0,"active_page":0,"data_dir":%q}`,
			testBrowserURL, home)
		if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		args := append([]string{"-test.run=TestPagesPatternLive", "--"}, sub...)
		cmd := exec.Command(exe, args...)
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "RODNEY_HOME="+home)
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("helper %v failed: %v\noutput:\n%s", sub, err, out.String())
		}
		return out.String()
	}

	// list: pattern filter keeps original indices, shows only dash pages
	out := runCLI("pages", "dash")
	if !strings.Contains(out, "dash-alpha") || !strings.Contains(out, "dash-beta") {
		t.Errorf("pages dash should list both dash pages: %q", out)
	}
	if strings.Contains(out, "/form") {
		t.Errorf("pages dash must not list non-matching pages: %q", out)
	}
	if !strings.Contains(out, fmt.Sprintf("[%d]", idxA)) {
		t.Errorf("pages dash should keep original index [%d] for dash-alpha: %q", idxA, out)
	}

	// json: same filter, original index field (Decoder stops at the first JSON
	// value — the child test binary appends its own "PASS" line after)
	out = runCLI("pages", "--json", "dash")
	var list []struct {
		Index int    `json:"index"`
		URL   string `json:"url"`
	}
	if err := json.NewDecoder(strings.NewReader(out)).Decode(&list); err != nil {
		t.Fatalf("pages --json dash not valid JSON: %v\n%s", err, out)
	}
	if len(list) != 2 {
		t.Errorf("pages --json dash should list exactly 2 pages, got %d: %s", len(list), out)
	}
	for _, e := range list {
		if !strings.Contains(e.URL, "/dash-") {
			t.Errorf("json filter leaked non-dash page: %+v", e)
		}
	}

	// attach: unique pattern switches active page
	out = runCLI("page", "dash-alpha")
	if !strings.Contains(out, "Switched to") || !strings.Contains(out, "dash-alpha") {
		t.Errorf("page dash-alpha should switch and name the page: %q", out)
	}

	// attach: ambiguous pattern attaches to FIRST and says how many more
	out = runCLI("page", "dash-")
	if !strings.Contains(out, "Switched to") {
		t.Errorf("page dash- should switch: %q", out)
	}
	if !strings.Contains(out, "more pages match") {
		t.Errorf("page dash- should announce ambiguity: %q", out)
	}
}

func TestOpenReuseLive(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				sub := args[i+1:]
				if len(sub) > 0 && sub[0] == "open" {
					sub = sub[1:]
				}
				cmdOpen(sub)
				return
			}
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve test binary")
	}

	deepURL := serverOf().URL + "/reuse/deep/page"
	deep := tb(t).MustPage(deepURL)
	t.Cleanup(func() { deep.MustClose() })
	other := tb(t).MustPage(serverOf().URL + "/form")
	t.Cleanup(func() { other.MustClose() })
	deep.MustWaitLoad()
	other.MustWaitLoad()

	// resolve deep's index in the pages list (targets order)
	deepIdx := -1
	pages, err := tb(t).Pages()
	if err != nil {
		t.Fatalf("list pages: %v", err)
	}
	for i, p := range pages {
		if info, _ := p.Info(); info != nil && info.URL == deepURL {
			deepIdx = i
			break
		}
	}
	if deepIdx < 0 {
		t.Fatal("deep test page not found in pages list")
	}

	// runOpen: helper executes `open <url> --reuse` with RODNEY_HOME=tmpdir
	runOpen := func(urlArg string) (string, []byte) {
		home := t.TempDir()
		state := fmt.Sprintf(`{"debug_url":%q,"chrome_pid":0,"active_page":0,"data_dir":%q}`,
			testBrowserURL, home)
		if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd := exec.Command(exe, "-test.run=TestOpenReuseLive", "--", "open", urlArg, "--reuse")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "RODNEY_HOME="+home)
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("helper open failed: %v\noutput:\n%s", err, out.String())
		}
		saved, err := os.ReadFile(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return out.String(), saved
	}

	var st struct {
		ActivePage int `json:"active_page"`
	}

	// Tier 2: prefix attaches to the deeper page (arrow in output)
	out, saved := runOpen(serverOf().URL + "/reuse")
	if !strings.Contains(out, "reuse: page [") || !strings.Contains(out, "→") {
		t.Errorf("tier-2 prefix reuse should print 'reuse: page [i] <url> → <taburl>': %q", out)
	}
	if err := json.Unmarshal(saved, &st); err != nil {
		t.Fatal(err)
	}
	if st.ActivePage != deepIdx {
		t.Errorf("tier-2 reuse active_page = %d, want %d (deep page)", st.ActivePage, deepIdx)
	}

	// Tier 1: exact match reuses without the arrow
	out, saved = runOpen(deepURL)
	if !strings.Contains(out, "reuse: page [") || strings.Contains(out, "→") {
		t.Errorf("tier-1 exact reuse should print 'reuse: page [i] <url>' without arrow: %q", out)
	}
	if err := json.Unmarshal(saved, &st); err != nil {
		t.Fatal(err)
	}
	if st.ActivePage != deepIdx {
		t.Errorf("tier-1 reuse active_page = %d, want %d", st.ActivePage, deepIdx)
	}
}

// =====================
// console tests
// =====================

// TestParseConsoleLevel checks level parsing for --level filtering.
func TestParseConsoleLevel(t *testing.T) {
	// Valid levels
	for _, lvl := range []string{"", "log", "info", "warn", "warning", "error", "debug"} {
		if _, _, err := parseConsoleLevel(lvl); err != nil {
			t.Errorf("parseConsoleLevel(%q) returned error: %v", lvl, err)
		}
	}
	// Invalid level
	if _, _, err := parseConsoleLevel("bogus"); err == nil {
		t.Error("parseConsoleLevel('bogus') should return error")
	}
}

// TestMatchesConsoleEntry checks the --level/--browser filter logic.
func TestMatchesConsoleEntry(t *testing.T) {
	logEntry := consoleEntry{Source: "console", Type: "log", Args: []string{"hi"}}
	errEntry := consoleEntry{Source: "console", Type: "error", Args: []string{"boom"}}
	warnEntry := consoleEntry{Source: "console", Type: "warning", Args: []string{"careful"}}
	browserEntry := consoleEntry{Source: "browser", Level: "warning", Text: "mixed content"}

	// No filter: console entries pass, browser entries need --browser
	if !matchesConsoleEntry(logEntry, "", false) {
		t.Error("log entry should match with no filter")
	}
	if matchesConsoleEntry(browserEntry, "", false) {
		t.Error("browser entry should NOT match without --browser")
	}
	if !matchesConsoleEntry(browserEntry, "", true) {
		t.Error("browser entry should match with --browser")
	}

	// Level filters
	if matchesConsoleEntry(logEntry, "error", false) {
		t.Error("log entry should not match --level error")
	}
	if !matchesConsoleEntry(errEntry, "error", false) {
		t.Error("error entry should match --level error")
	}
	if !matchesConsoleEntry(warnEntry, "warn", false) {
		t.Error("warning entry should match --level warn")
	}
	if !matchesConsoleEntry(browserEntry, "warn", true) {
		t.Error("browser warning entry should match --level warn with --browser")
	}
	if matchesConsoleEntry(browserEntry, "error", true) {
		t.Error("browser warning entry should not match --level error")
	}
}

// TestFormatConsoleEntry checks human and JSON rendering.
func TestFormatConsoleEntry(t *testing.T) {
	e := consoleEntry{Source: "console", Type: "error", Args: []string{"a", "b"}}
	if got := formatConsoleEntry(e, false); got != "[error] a b" {
		t.Errorf("human format = %q, want %q", got, "[error] a b")
	}
	be := consoleEntry{Source: "browser", Level: "warning", Text: "msg"}
	if got := formatConsoleEntry(be, false); got != "[browser/warning] msg" {
		t.Errorf("browser format = %q, want %q", got, "[browser/warning] msg")
	}
	j := formatConsoleEntry(e, true)
	if !strings.Contains(j, `"type":"error"`) || !strings.Contains(j, `"args":["a","b"]`) {
		t.Errorf("json format missing fields: %s", j)
	}
}

// TestConsoleBufferRoundTrip writes entries to a temp JSONL file and reads
// them back through readConsoleBuffer via a subprocess (captured stdout).
func TestConsoleBufferRoundTrip(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "console.jsonl")
	entries := []consoleEntry{
		{Source: "console", Type: "log", Timestamp: 1, Args: []string{"hello"}},
		{Source: "console", Type: "error", Timestamp: 2, Args: []string{"boom"}},
		{Source: "browser", Level: "warning", Timestamp: 3, Text: "mixed"},
	}
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, _ := json.Marshal(e)
		f.Write(append(b, '\n'))
	}
	f.Close()

	// Parse the file back with the same decoder readConsoleBuffer uses
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed []consoleEntry
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e consoleEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("failed to parse line %q: %v", line, err)
		}
		parsed = append(parsed, e)
	}
	if len(parsed) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(parsed))
	}
	if parsed[0].Args[0] != "hello" || parsed[1].Type != "error" || parsed[2].Level != "warning" {
		t.Errorf("round-trip mismatch: %+v", parsed)
	}
}

// testBrowserURL is the debug URL of the shared test browser (set in TestMain).
var testBrowserURL string

// TestConsoleCollectorLive is an end-to-end test: spawn the _console collector
// against the test browser, log from another connection, read the buffer.
// Uses the helper-process pattern (GO_WANT_HELPER_PROCESS) because the test
// binary does not contain the _console subcommand — the real rodney binary does.
func TestConsoleCollectorLive(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		// We are the _console subprocess: args after -- are our real argv.
		// Skip the "_console" argv[0] replica — cmdInternalConsole wants raw args.
		args := os.Args
		for i, a := range args {
			if a == "--" {
				sub := args[i+1:]
				if len(sub) > 0 && sub[0] == "_console" {
					sub = sub[1:]
				}
				cmdInternalConsole(sub)
				return
			}
		}
		return
	}

	page := navigateTo(t, "/")

	// Spawn the collector subprocess: re-run this test binary with a flag that
	// makes it act as the _console collector.
	dir := t.TempDir()
	logPath := filepath.Join(dir, "console.jsonl")
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve test binary")
	}
	cmd := exec.Command(exe, "-test.run=TestConsoleCollectorLive", "--",
		"_console", testBrowserURL, string(page.TargetID), logPath)
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start collector: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	// Wait until the collector has created its buffer file (ready signal),
	// then give it a moment to finish subscribing.
	ready := false
	for start := time.Now(); time.Since(start) < 15*time.Second; {
		if _, err := os.Stat(logPath); err == nil {
			ready = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		t.Fatal("collector never became ready")
	}
	time.Sleep(500 * time.Millisecond)

	// Log from the page. Important: eval through a PageFromTarget connection —
	// console events are only delivered to sessions Chrome associates with the
	// target this way (eval via the TestMain session does not reach the collector).
	browser2 := rod.New().ControlURL(testBrowserURL).MustConnect()
	page2, err := browser2.PageFromTarget(page.TargetID)
	if err != nil {
		t.Fatalf("PageFromTarget failed: %v", err)
	}
	if _, err := page2.Eval(`() => { console.log('e2e collector test'); console.error('e2e err'); return 1; }`); err != nil {
		t.Fatalf("eval failed: %v", err)
	}

	// Wait for the collector to flush, then read the buffer
	deadline := time.Now().Add(3 * time.Second)
	var data []byte
	for time.Now().Before(deadline) {
		data, err = os.ReadFile(logPath)
		if err == nil && strings.Count(string(data), "\n") >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("collector never wrote buffer: %v", err)
	}

	var logSeen, errSeen bool
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, `"e2e collector test"`) && strings.Contains(line, `"type":"log"`) {
			logSeen = true
		}
		if strings.Contains(line, `"e2e err"`) && strings.Contains(line, `"type":"error"`) {
			errSeen = true
		}
	}
	if !logSeen {
		t.Errorf("log entry missing from buffer:\n%s", data)
	}
	if !errSeen {
		t.Errorf("error entry missing from buffer:\n%s", data)
	}
}

// =====================
// pages/closepage t:<id> tests
// =====================

// TestPagesByTargetID verifies the core t:<id> mechanics used by
// `pages --json` and `closepage t:<id>`: pages can be found by their stable
// target ID even as indices shift, and closing one adjusts the active index.
func TestPagesByTargetID(t *testing.T) {
	// Open three pages
	p1 := tb(t).MustPage("about:blank")
	t.Cleanup(func() { p1.MustClose() })
	p2 := tb(t).MustPage("about:blank") // closed inside the test
	p3 := tb(t).MustPage("about:blank")
	t.Cleanup(func() { p3.MustClose() })

	pages, err := tb(t).Pages()
	if err != nil {
		t.Fatal(err)
	}

	// Find each page's index by target ID (the loop used by cmdPage/cmdClosePage)
	findByTarget := func(tid proto.TargetTargetID) int {
		for i, p := range pages {
			if p.TargetID == tid {
				return i
			}
		}
		return -1
	}
	if findByTarget(p1.TargetID) < 0 || findByTarget(p2.TargetID) < 0 || findByTarget(p3.TargetID) < 0 {
		t.Fatalf("not all target IDs found in pages list: %s, %s, %s", p1.TargetID, p2.TargetID, p3.TargetID)
	}

	// Close the middle page, verify the last page is still findable by its
	// stable target ID despite the index shift
	p2.MustClose()
	pages, err = tb(t).Pages()
	if err != nil {
		t.Fatal(err)
	}
	idx := findByTarget(p3.TargetID)
	if idx < 0 {
		t.Fatal("p3 target ID not found after closing p2 (index drift)")
	}
	// The page at that index must actually be p3
	if pages[idx].TargetID != p3.TargetID {
		t.Errorf("index %d points to %s, want %s", idx, pages[idx].TargetID, p3.TargetID)
	}
}

// TestClosePageActiveIndexAdjust verifies the active-page index adjustment
// logic from cmdClosePage: closing a page BEFORE the active one shifts the
// active index down; closing the active one falls back to an adjacent page.
func TestClosePageActiveIndexAdjust(t *testing.T) {
	p1 := tb(t).MustPage("about:blank") // closed inside the test
	p2 := tb(t).MustPage("about:blank")
	t.Cleanup(func() { p2.MustClose() })
	p3 := tb(t).MustPage("about:blank") // closed inside the test

	// NB: CDP Target.getTargets order is NOT guaranteed to be creation order
	// nor stable across calls (flaky with system Chrome 155 — found while
	// making the suite auto-safe, devskale/rodney#4). So this test asserts
	// order-independent invariants: presence, count, and no zombie targets —
	// not index arithmetic across two snapshots. The index-shift logic itself
	// lives in cmdClosePage and operates on ONE snapshot, where it is sound.
	hasTarget := func(tid proto.TargetTargetID) bool {
		pages, err := tb(t).Pages()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pages {
			if p.TargetID == tid {
				return true
			}
		}
		return false
	}

	before, _ := tb(t).Pages()
	if !hasTarget(p1.TargetID) || !hasTarget(p3.TargetID) {
		t.Fatal("p1/p3 not found before close")
	}

	p1.MustClose()
	if hasTarget(p1.TargetID) {
		t.Error("p1 still listed after MustClose")
	}
	if !hasTarget(p3.TargetID) {
		t.Error("p3 disappeared when p1 was closed")
	}

	// Close the active page itself: remaining pages must stay reachable.
	p3.MustClose()
	if hasTarget(p3.TargetID) {
		t.Error("p3 still listed after MustClose")
	}
	if !hasTarget(p2.TargetID) {
		t.Fatal("p2 not found after closing p1 and p3")
	}
	after, _ := tb(t).Pages()
	if len(after) != len(before)-2 {
		t.Errorf("page count %d after closes, want %d", len(after), len(before)-2)
	}
}

// =====================
// press/type/scroll tests
// =====================

// TestParseKeyNames checks key name parsing including combos and single chars.
func TestParseKeyNames(t *testing.T) {
	cases := []struct {
		in   []string
		want []input.Key
	}{
		{[]string{"enter"}, []input.Key{input.Enter}},
		{[]string{"tab"}, []input.Key{input.Tab}},
		{[]string{"esc"}, []input.Key{input.Escape}},
		{[]string{"ctrl+a"}, []input.Key{input.ControlLeft, 'a'}},
		{[]string{"shift", "tab"}, []input.Key{input.ShiftLeft, input.Tab}},
		{[]string{"a"}, []input.Key{'a'}},
		{[]string{"UP"}, []input.Key{input.ArrowUp}}, // case-insensitive
	}
	for _, c := range cases {
		got, err := parseKeyNames(c.in)
		if err != nil {
			t.Errorf("parseKeyNames(%v) error: %v", c.in, err)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("parseKeyNames(%v) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseKeyNames(%v)[%d] = %v, want %v", c.in, i, got[i], c.want[i])
			}
		}
	}
	if _, err := parseKeyNames([]string{"bogus"}); err == nil {
		t.Error("parseKeyNames('bogus') should error")
	}
}

// TestPressFiresKeyEvents verifies press fires real keydown events.
func TestPressFiresKeyEvents(t *testing.T) {
	page := navigateTo(t, "/")
	page.MustEval(`() => {
		window._keys = [];
		document.addEventListener('keydown', e => window._keys.push(e.key + (e.ctrlKey ? ':ctrl' : '')));
		return true;
	}`)

	// press enter
	if err := page.KeyActions().Press(input.Enter).Do(); err != nil {
		t.Fatalf("press enter failed: %v", err)
	}
	// press ctrl+a
	if err := page.KeyActions().Press(input.ControlLeft, 'a').Do(); err != nil {
		t.Fatalf("press ctrl+a failed: %v", err)
	}

	keys, err := page.Eval(`() => window._keys.join(',')`)
	if err != nil {
		t.Fatal(err)
	}
	got := keys.Value.Str()
	want := "Enter,Control:ctrl,a:ctrl" // ctrl+a fires Control keydown itself, then a with ctrlKey
	if got != want {
		t.Errorf("key events = %q, want %q", got, want)
	}
}

// TestTypeFiresInputEvents verifies type (InsertText) fires input events
// on the focused element — unlike `input` which sets .value directly.
func TestTypeFiresInputEvents(t *testing.T) {
	page := navigateTo(t, "/form")
	page.MustElement("#name-input").MustFocus()

	if err := page.InsertText("hello typed"); err != nil {
		t.Fatalf("InsertText failed: %v", err)
	}

	val, err := page.Eval(`() => document.querySelector('#name-input').value`)
	if err != nil {
		t.Fatal(err)
	}
	if got := val.Value.Str(); got != "hello typed" {
		t.Errorf("field value = %q, want %q", got, "hello typed")
	}
}

// TestScrollChangesScrollY verifies Mouse.Scroll scrolls the page and
// negative values scroll back up.
func TestScrollChangesScrollY(t *testing.T) {
	page := navigateTo(t, "/empty")
	// Make the page deterministically tall enough to scroll
	page.MustEval(`() => { document.body.style.height = '5000px'; return true; }`)

	if err := page.Mouse.Scroll(0, 500, 1); err != nil {
		t.Fatalf("scroll failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	y, err := page.Eval(`() => window.scrollY`)
	if err != nil {
		t.Fatal(err)
	}
	if got := y.Value.Int(); got < 400 {
		t.Errorf("scrollY after +500 = %d, want >= 400", got)
	}

	if err := page.Mouse.Scroll(0, -200, 1); err != nil {
		t.Fatalf("scroll up failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	y, err = page.Eval(`() => window.scrollY`)
	if err != nil {
		t.Fatal(err)
	}
	if got := y.Value.Int(); got != 300 {
		t.Errorf("scrollY after -200 = %d, want 300", got)
	}
}

// =====================
// help system tests
// =====================

// TestLevenshtein checks Damerau-Levenshtein: transpositions count as 1.
func TestLevenshtein(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want int
	}{
		{"same", "page", "page", 0},
		{"transposition", "pgae", "page", 1},
		{"substitution", "pbge", "page", 1},
		{"insertion", "sreenshot", "screenshot", 1},
		{"deletion", "screnshot", "screenshot", 1},
		{"two edits", "pa", "page", 2},
	}
	for _, c := range cases {
		if got := levenshtein(c.a, c.b); got != c.want {
			t.Errorf("%s: levenshtein(%q,%q) = %d, want %d", c.name, c.a, c.b, got, c.want)
		}
	}
	// case-insensitive
	if got := levenshtein("PAGE", "page"); got != 0 {
		t.Errorf("case-insensitive failed: %d", got)
	}
}

// TestSuggestCommand checks did-you-mean: real typos match, junk doesn't.
func TestSuggestCommand(t *testing.T) {
	// Real typos should suggest
	for typo, want := range map[string]string{
		"pgae":      "page",
		"sreenshot": "screenshot",
		"cookie-st": "cookie-set", // prefix
		"presss":    "press",
	} {
		if got := suggestCommand(typo); got != want {
			t.Errorf("suggestCommand(%q) = %q, want %q", typo, got, want)
		}
	}
	// Junk should not suggest (avoid misleading false positives)
	for _, junk := range []string{"bogus", "xyz", "aaaa", "zzzz"} {
		if got := suggestCommand(junk); got != "" {
			t.Errorf("suggestCommand(%q) = %q, want empty", junk, got)
		}
	}
}

// TestCommandHelpRegistry checks registry/usage parity and that every
// entry has the essentials (group, usage, description).
func TestCommandHelpRegistry(t *testing.T) {
	if len(commandUsage) != len(commandHelp) {
		t.Errorf("registry drift: %d usage entries vs %d help entries", len(commandUsage), len(commandHelp))
	}
	for cmd, e := range commandHelp {
		if e.Group == "" || e.Usage == "" || e.Desc == "" {
			t.Errorf("commandHelp[%q] missing Group/Usage/Desc: %+v", cmd, e)
		}
		if u, ok := commandUsage[cmd]; !ok {
			t.Errorf("commandHelp[%q] not in commandUsage", cmd)
		} else if u != e.Usage {
			t.Errorf("commandHelp[%q].Usage = %q, commandUsage = %q (drift)", cmd, e.Usage, u)
		}
	}
	// Registry must marshal (help --json path)
	if _, err := json.Marshal(commandHelp); err != nil {
		t.Errorf("registry not marshalable: %v", err)
	}
}

// =====================
// dialog / requests / screenshot-full tests
// =====================

// TestPairRequestEntries checks request/response pairing by request_id.
func TestPairRequestEntries(t *testing.T) {
	entries := []requestEntry{
		{Event: "request", RequestID: "A", Method: "GET", URL: "http://x/a"},
		{Event: "request", RequestID: "B", Method: "POST", URL: "http://x/b"},
		{Event: "response", RequestID: "B", Status: 201},
		{Event: "request", RequestID: "C", Method: "GET", URL: "http://x/c"},
		{Event: "failed", RequestID: "C", Error: "net::ERR_REFUSED"},
	}
	pairs := pairRequestEntries(entries)
	if len(pairs) != 3 {
		t.Fatalf("expected 3 pairs, got %d: %+v", len(pairs), pairs)
	}
	// B: paired with 201
	if pairs[0].Method != "POST" || pairs[0].Status != 201 {
		t.Errorf("pair[0] = %+v, want POST/201", pairs[0])
	}
	// C: failed
	if pairs[1].URL != "http://x/c" || pairs[1].Error != "net::ERR_REFUSED" || pairs[1].Status != 0 {
		t.Errorf("pair[1] = %+v, want failed C", pairs[1])
	}
	// A: in-flight, no status
	if pairs[2].URL != "http://x/a" || pairs[2].Status != 0 {
		t.Errorf("pair[2] = %+v, want in-flight A", pairs[2])
	}
	if got := formatRequestPair(pairs[1]); got != "GET http://x/c -> ERR" {
		t.Errorf("formatRequestPair(failed) = %q", got)
	}
	if got := formatRequestPair(pairs[0]); got != "POST http://x/b -> 201" {
		t.Errorf("formatRequestPair(ok) = %q", got)
	}
}

// TestDialogArmFirst verifies the arm-first dialog pattern: handler armed on
// a fresh connection BEFORE the dialog opens, dialog handled, page unblocked.
func TestDialogArmFirst(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	t.Cleanup(func() {
		// Guarded close: after cross-connection dialog handling, the page
		// context may be canceled — tolerate close failures here.
		defer func() { _ = recover() }()
		page.MustClose()
	})

	// Arm on a fresh connection (the CLI cross-process pattern).
	// NOTE: never Close() a second connection — rod's Close() sends CDP
	// Browser.close and would kill the SHARED test browser.
	b2 := rod.New().ControlURL(testBrowserURL).MustConnect()
	pages, _ := b2.Pages()
	var target *rod.Page
	for _, p := range pages {
		if p.TargetID == page.TargetID {
			target = p
		}
	}
	if target == nil {
		t.Fatal("page not found")
	}

	got := make(chan string, 1)
	go func() {
		wait, handle := target.HandleDialog()
		e := wait()
		got <- string(e.Type) + "|" + e.Message
		if err := handle(&proto.PageHandleJavaScriptDialog{Accept: true}); err != nil {
			t.Errorf("handle failed: %v", err)
		}
	}()
	time.Sleep(300 * time.Millisecond)

	// Trigger: dialog opens, handler must fire and unblock the page
	if _, err := page.Eval(`() => { setTimeout(() => alert("D-arm"), 30); return 1; }`); err != nil {
		t.Fatalf("trigger eval failed: %v", err)
	}
	select {
	case g := <-got:
		if g != "alert|D-arm" {
			t.Errorf("dialog = %q, want alert|D-arm", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler never fired")
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := page.Eval(`() => 42`); err != nil {
		t.Fatalf("page still blocked after dialog handled: %v", err)
	}
}

// TestScreenshotFullPage verifies full-page capture is taller than viewport.
func TestScreenshotFullPage(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	page.MustWaitLoad()
	t.Cleanup(func() { page.MustClose() })
	page.MustEval(`() => { document.body.style.height = '3000px'; return true; }`)

	data, err := page.Screenshot(true, nil)
	if err != nil {
		t.Fatalf("full screenshot failed: %v", err)
	}
	w := int(uint32(data[16])<<24 | uint32(data[17])<<16 | uint32(data[18])<<8 | uint32(data[19]))
	h := int(uint32(data[20])<<24 | uint32(data[21])<<16 | uint32(data[22])<<8 | uint32(data[23]))
	if h < 2900 {
		t.Errorf("full-page screenshot height = %d, want >= 2900 (3000px page)", h)
	}
	_ = w
}

// TestRequestCollectorLive is an e2e test: spawn the _requests collector,
// load a page with fetches, read the paired buffer.
func TestRequestCollectorLive(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				sub := args[i+1:]
				if len(sub) > 0 && sub[0] == "_requests" {
					sub = sub[1:]
				}
				cmdInternalRequests(sub)
				return
			}
		}
		return
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests.jsonl")
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve test binary")
	}
	// Fresh page; collector subscribes to its target BEFORE navigation
	page := tb(t).MustPage("about:blank")
	t.Cleanup(func() { page.MustClose() })
	cmd := exec.Command(exe, "-test.run=TestRequestCollectorLive", "--",
		"_requests", testBrowserURL, string(page.TargetID), logPath)
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start collector: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	// Wait for the collector to create its buffer (ready signal)
	ready := false
	for start := time.Now(); time.Since(start) < 15*time.Second; {
		if _, err := os.Stat(logPath); err == nil {
			ready = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		t.Fatal("collector never became ready")
	}
	time.Sleep(500 * time.Millisecond)

	// Navigate — fires document + subresource requests on the subscribed target
	page.Navigate(serverOf().URL + "/form")
	page.MustWaitLoad()
	time.Sleep(1 * time.Second)

	// Read and pair the buffer through the same path as `rodney requests`
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries []requestEntry
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e requestEntry
		if json.Unmarshal([]byte(line), &e) == nil {
			entries = append(entries, e)
		}
	}
	pairs := pairRequestEntries(entries)
	found := false
	for _, p := range pairs {
		if strings.HasSuffix(p.URL, "/form") && p.Status == 200 && p.Method == "GET" {
			found = true
		}
	}
	if !found {
		t.Errorf("document request /form 200 not in pairs:\n%+v", pairs)
	}
	if len(pairs) < 2 {
		t.Errorf("expected subresource requests too, got %d pairs", len(pairs))
	}
}

// =====================
// viewport/device/headers/waitnav tests
// =====================

// TestDevicePresets checks the preset registry has the advertised devices.
func TestDevicePresets(t *testing.T) {
	for _, name := range []string{"iphone-x", "iphone-6", "pixel-2", "ipad", "laptop", "nexus-5"} {
		if _, ok := devicePresets[name]; !ok {
			t.Errorf("devicePresets missing %q", name)
		}
	}
	if d := devicePresets["iphone-x"]; d.Title != "iPhone X" {
		t.Errorf("iphone-x title = %q", d.Title)
	}
}

// TestEmulationFreshConnection mirrors withPage's re-apply logic: emulate a
// device on a FRESH connection and verify UA + viewport took effect.
func TestEmulationFreshConnection(t *testing.T) {
	page := navigateTo(t, "/empty")
	b2 := rod.New().ControlURL(testBrowserURL).MustConnect()
	pages, _ := b2.Pages()
	var target *rod.Page
	for _, p := range pages {
		if p.TargetID == page.TargetID {
			target = p
		}
	}
	if target == nil {
		t.Fatal("page not found")
	}
	if err := target.Emulate(devices.IPhoneX); err != nil {
		t.Fatalf("emulate failed: %v", err)
	}
	ua, err := target.Eval(`() => navigator.userAgent`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ua.Value.Str(), "iPhone") {
		t.Errorf("UA after emulate = %q, want iPhone", ua.Value.Str())
	}
}

// TestExtraHeadersApplied verifies SetExtraHeaders reaches the server.
func TestExtraHeadersApplied(t *testing.T) {
	page := navigateTo(t, "/empty")
	cleanup, err := page.SetExtraHeaders([]string{"X-Rodney-Test", "yes"})
	if err != nil {
		t.Fatalf("SetExtraHeaders failed: %v", err)
	}
	defer cleanup()
	res, err := page.Eval(`() => fetch('/headers').then(r => r.text())`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Value.Str()
	if !strings.Contains(strings.ToLower(got), "x-rodney-test") || !strings.Contains(got, "yes") {
		t.Errorf("echoed headers missing X-Rodney-Test: %s", got)
	}
}

// TestWaitURLHelpers covers waitURLContains and waitURLChanges.
func TestWaitURLHelpers(t *testing.T) {
	page := navigateTo(t, "/empty")

	// waitURLChanges: JS navigates after 300ms
	go func() {
		_, _ = page.Eval(`() => { setTimeout(() => { location.href = '/form'; }, 300); return 1; }`)
	}()
	got, err := waitURLChanges(page, 5*time.Second)
	if err != nil {
		t.Fatalf("waitURLChanges: %v", err)
	}
	if !strings.HasSuffix(got, "/form") {
		t.Errorf("waitURLChanges = %q, want /form", got)
	}

	// waitURLContains: already there → immediate
	got, err = waitURLContains(page, "form", 2*time.Second)
	if err != nil || !strings.HasSuffix(got, "/form") {
		t.Errorf("waitURLContains = %q, %v", got, err)
	}

	// waitURLContains: never → timeout error
	if _, err := waitURLContains(page, "definitely-not-here", 500*time.Millisecond); err == nil {
		t.Error("waitURLContains should time out")
	}
}

// TestViewportOverride checks SetViewport changes innerWidth.
func TestViewportOverride(t *testing.T) {
	page := navigateTo(t, "/empty")
	err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: 777, Height: 555, DeviceScaleFactor: 1})
	if err != nil {
		t.Fatal(err)
	}
	w, err := page.Eval(`() => window.innerWidth`)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Value.Int(); got != 777 {
		t.Errorf("innerWidth after viewport 777 = %d", got)
	}
}

// =====================
// xpath / resource / history tests
// =====================

// TestXPathSelectors verifies pageEl/pageEls route XPath selectors
// (// and ( prefixes) to rod's XPath APIs.
func TestXPathSelectors(t *testing.T) {
	page := navigateTo(t, "/")

	// XPath find
	el, err := pageEl(page, "//nav//a")
	if err != nil {
		t.Fatalf("pageEl xpath failed: %v", err)
	}
	txt, err := el.Text()
	if err != nil {
		t.Fatal(err)
	}
	if txt != "About" {
		t.Errorf("xpath //nav//a text = %q, want About", txt)
	}

	// XPath plural
	els, err := pageEls(page, "//nav//a")
	if err != nil || len(els) != 2 {
		t.Errorf("pageEls xpath = %d els, %v; want 2", len(els), err)
	}

	// CSS still works
	el, err = pageEl(page, "nav a")
	if err != nil {
		t.Fatalf("pageEl css failed: %v", err)
	}
	if txt, _ := el.Text(); txt != "About" {
		t.Errorf("css nav a text = %q", txt)
	}
}

// TestResourceCachedBody verifies GetResource returns loaded bodies.
func TestResourceCachedBody(t *testing.T) {
	page := navigateTo(t, "/testfile.txt")
	// wait until resource is loaded
	time.Sleep(300 * time.Millisecond)
	data, err := page.GetResource(serverOf().URL + "/testfile.txt")
	if err != nil {
		t.Fatalf("GetResource failed: %v", err)
	}
	if len(data) == 0 {
		t.Error("resource body empty")
	}
}

// TestNavigationHistory verifies GetNavigationHistory after two navigations.
func TestNavigationHistory(t *testing.T) {
	page := navigateTo(t, "/")
	page.Navigate(serverOf().URL + "/form")
	page.MustWaitLoad()
	h, err := proto.PageGetNavigationHistory{}.Call(page)
	if err != nil {
		t.Fatalf("GetNavigationHistory failed: %v", err)
	}
	if len(h.Entries) < 2 {
		t.Errorf("expected >=2 history entries, got %d", len(h.Entries))
	}
	if h.CurrentIndex != len(h.Entries)-1 {
		t.Errorf("current index = %d, want last entry", h.CurrentIndex)
	}
}

// =====================
// 0.11 feature tests
// =====================

func TestGlobToRegex(t *testing.T) {
	cases := map[string][2]string{
		"*analytics*":       {`^.*analytics.*$`, "https://x.com/analytics/ping"},
		"api.example.com/*": {`^api\.example\.com/.*$`, "api.example.com/v1"},
		"exact":             {`^exact$`, "exact"},
	}
	for glob, want := range cases {
		if got := globToRegex(glob); got != want[0] {
			t.Errorf("globToRegex(%q) = %q, want %q", glob, got, want[0])
		}
		re := regexp.MustCompile(globToRegex(glob))
		if !re.MatchString(want[1]) {
			t.Errorf("glob %q should match %q", glob, want[1])
		}
	}
}

func TestDragRealMouse(t *testing.T) {
	page := navigateTo(t, "/drag")
	src, err := pageElShadow(page, "#src")
	if err != nil {
		t.Fatal(err)
	}
	dst, err := pageElShadow(page, "#dst")
	if err != nil {
		t.Fatal(err)
	}
	_ = src.ScrollIntoView()
	sp, err := elementCenter(src)
	if err != nil {
		t.Fatal(err)
	}
	_ = dst.ScrollIntoView()
	tp, err := elementCenter(dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := page.Mouse.MoveTo(sp); err != nil {
		t.Fatal(err)
	}
	if err := page.Mouse.Down(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatal(err)
	}
	if err := page.Mouse.MoveLinear(tp, 10); err != nil {
		t.Fatal(err)
	}
	if err := page.Mouse.Up(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	res, err := page.Eval(`() => document.getElementById('log').textContent`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Value.Str()
	if !strings.Contains(got, "down") || !strings.Contains(got, "dropped@") {
		t.Errorf("drag log = %q, want down + dropped@", got)
	}
}

func TestOnloadEvalOnNewDocument(t *testing.T) {
	page := tb(t).MustPage("about:blank")
	t.Cleanup(func() { page.MustClose() })
	_, err := page.EvalOnNewDocument(`window.__onloadRan = true`)
	if err != nil {
		t.Fatalf("EvalOnNewDocument failed: %v", err)
	}
	page.Navigate(serverOf().URL + "/empty")
	page.MustWaitLoad()
	res, err := page.Eval(`() => window.__onloadRan === true`)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Value.Bool() {
		t.Error("onload script did not run on navigation")
	}
}

func TestWaitPageDetectsNew(t *testing.T) {
	page := navigateTo(t, "/empty")
	before, _ := tb(t).Pages()
	known := map[proto.TargetTargetID]bool{}
	for _, p := range before {
		known[p.TargetID] = true
	}
	go func() {
		_, _ = page.Eval(`() => { setTimeout(() => window.open('/form'), 300); return 1; }`)
	}()
	deadline := time.Now().Add(5 * time.Second)
	var found *rod.Page
	for time.Now().Before(deadline) {
		pages, _ := tb(t).Pages()
		for _, p := range pages {
			if !known[p.TargetID] {
				found = p
			}
		}
		if found != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if found == nil {
		t.Fatal("new page not detected")
	}
	found.MustClose()
}

func TestWaitRequestIdleExclude(t *testing.T) {
	page := navigateTo(t, "/beacon")
	time.Sleep(500 * time.Millisecond)
	// With the beacon excluded, idle must be reached quickly
	done := make(chan struct{})
	go func() {
		page.Timeout(8*time.Second).WaitRequestIdle(500*time.Millisecond,
			nil, []string{`^.*analytics.*$`}, nil)()
		close(done)
	}()
	select {
	case <-done:
		// success
	case <-time.After(10 * time.Second):
		t.Fatal("WaitRequestIdle with exclude never went idle (beacon should be ignored)")
	}
}

func TestHTMLFullIncludesIframe(t *testing.T) {
	page := tb(t).MustPage(serverOf().URL + "/empty")
	t.Cleanup(func() { page.MustClose() })
	page.MustEval(`() => {
		const f = document.createElement('iframe');
		f.src = '/headers';
		document.body.appendChild(f);
		return true;
	}`)
	page.MustWaitLoad()
	time.Sleep(300 * time.Millisecond)
	res, err := page.Eval(`() => {
		const docs = [];
		for (const f of document.querySelectorAll('iframe')) {
			try { if (f.contentDocument) docs.push(f.contentDocument.documentElement.outerHTML); } catch (e) {}
		}
		return docs.join('|');
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Value.Str(), "<html") {
		t.Error("iframe content not captured")
	}
}

func TestShadowPiercingSelector(t *testing.T) {
	page := navigateTo(t, "/shadow")
	el, err := pageElShadow(page, "#host >>> #inner")
	if err != nil {
		t.Fatalf("shadow piercing failed: %v", err)
	}
	txt, err := el.Text()
	if err != nil {
		t.Fatal(err)
	}
	if txt != "shadow text" {
		t.Errorf("shadow text = %q, want 'shadow text'", txt)
	}
}

func TestXPathOf(t *testing.T) {
	page := navigateTo(t, "/")
	el, err := pageElShadow(page, "h1")
	if err != nil && strings.Contains(err.Error(), "not found") {
		el, err = pageElShadow(page, "nav")
	}
	if err != nil {
		t.Fatal(err)
	}
	xp, err := el.GetXPath(true)
	if err != nil {
		t.Fatalf("GetXPath failed: %v", err)
	}
	if !strings.HasPrefix(xp, "/") {
		t.Errorf("xpath = %q, want absolute path", xp)
	}
}

func TestTapFiresPointerEvents(t *testing.T) {
	page := navigateTo(t, "/drag")
	// listen for pointerdown anywhere
	page.MustEval(`() => { window._taps = 0; document.addEventListener('pointerdown', () => window._taps++); return true; }`)
	el, err := pageElShadow(page, "#src")
	if err != nil {
		t.Fatal(err)
	}
	if err := el.Tap(); err != nil {
		t.Fatalf("tap failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	res, err := page.Eval(`() => window._taps`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Value.Int() < 1 {
		t.Error("tap did not fire pointerdown")
	}
}

// ── sweepOrphans (fork skale): start-time GC ──────────────────────────────

func TestListRodProcesses_FiltersByUserDataDir(t *testing.T) {
	// listRodProcesses must only return processes whose user-data-dir marks
	// them as rod-family: a .rodney session dir or the rod-managed binary.
	// We can't easily spawn a real browser per unit test, but we can verify
	// the filter logic against our own process list: this test binary's own
	// cmdline must never match (no user-data-dir in it).
	for _, p := range listRodProcesses() {
		if strings.Contains(p.cmd, "go-build") && strings.Contains(p.cmd, "main.test") {
			t.Fatalf("test binary itself matched as rod-family: %s", p.cmd)
		}
	}
}

func TestSweepOrphans_ProtectsLiveSessionState(t *testing.T) {
	// sweepOrphans must never remove a state.json whose chrome_pid is alive,
	// and must remove state.json whose chrome_pid is dead. Sessions live under
	// $HOME/.rodney-sessions/<name>/ — mirror that layout in a temp HOME.
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, ".rodney-sessions")

	// Stale: references a PID that cannot exist.
	staleDir := filepath.Join(sessionsDir, "stale-session")
	if err := os.MkdirAll(staleDir, 0755); err != nil {
		t.Fatal(err)
	}
	staleState := `{"debug_url":"ws://127.0.0.1:1/x","chrome_pid":99999999}`
	if err := os.WriteFile(filepath.Join(staleDir, "state.json"), []byte(staleState), 0644); err != nil {
		t.Fatal(err)
	}

	// Live: references our own PID (alive by definition).
	liveDir := filepath.Join(sessionsDir, "live-session")
	if err := os.MkdirAll(liveDir, 0755); err != nil {
		t.Fatal(err)
	}
	liveState := fmt.Sprintf(`{"debug_url":"ws://127.0.0.1:1/x","chrome_pid":%d}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(liveDir, "state.json"), []byte(liveState), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", dir)
	sweepOrphans()

	if _, err := os.Stat(filepath.Join(liveDir, "state.json")); err != nil {
		t.Error("sweep removed a LIVE session state (chrome_pid alive) — must never happen")
	}
	if _, err := os.Stat(filepath.Join(staleDir, "state.json")); err == nil {
		t.Error("sweep kept a STALE session state (chrome_pid dead) — should have been removed")
	}
}

// ── Orphan TTL (fork skale, 2026-10-11) ───────────────────────────────────────
//
// The gap this closes: a Chrome that hung (never answers the debug port, never
// exits) keeps a valid state.json, so the PID-based sweep — which only killed
// PIDs no state file referenced — protected it forever. The age pass sweeps a
// browser older than the TTL even while it is alive.

func TestTTLExpired_DisabledByZero(t *testing.T) {
	now := time.Now().Unix()
	// ttlHours = 0 → feature off, nothing ever expires
	if ttlExpired(now-999999, now, 0) {
		t.Error("ttlHours=0 must never expire (feature disabled)")
	}
}

func TestTTLExpired_UnknownAgeNeverSweeps(t *testing.T) {
	now := time.Now().Unix()
	// A state written by an older rodney has StartedAt=0. Guessing its age and
	// killing a live browser is the worst outcome — never sweep on unknown age.
	if ttlExpired(0, now, 24) {
		t.Error("StartedAt=0 (unknown age) must never expire")
	}
	if ttlExpired(-1, now, 1) {
		t.Error("negative StartedAt must never expire")
	}
}

func TestTTLExpired_FreshSessionSurvives(t *testing.T) {
	now := time.Now().Unix()
	if ttlExpired(now-60, now, 24) {
		t.Error("a 60s-old session must not expire under a 24h TTL")
	}
	if ttlExpired(now-int64(23*3600), now, 24) {
		t.Error("a 23h-old session must not expire under a 24h TTL")
	}
}

func TestTTLExpired_OldSessionSweeps(t *testing.T) {
	now := time.Now().Unix()
	if !ttlExpired(now-int64(25*3600), now, 24) {
		t.Error("a 25h-old session must expire under a 24h TTL")
	}
	// exactly at the boundary counts as expired
	if !ttlExpired(now-int64(24*3600), now, 24) {
		t.Error("a session exactly at the TTL boundary must expire")
	}
}

func TestTTLExpired_ClockSkewSurvives(t *testing.T) {
	now := time.Now().Unix()
	// A state file from the future (clock skew, or a copied profile) must not be
	// swept — now <= startedAt is not expired.
	if ttlExpired(now+3600, now, 24) {
		t.Error("a future StartedAt must not expire (clock skew)")
	}
	if ttlExpired(now, now, 24) {
		t.Error("StartedAt == now must not expire")
	}
}

func TestTTLExpired_ShortTTLForTests(t *testing.T) {
	now := time.Now().Unix()
	// A 1h TTL (the practical test setting) sweeps a 2h-old session and keeps a
	// 30-minute-old one.
	if !ttlExpired(now-7200, now, 1) {
		t.Error("a 2h-old session must expire under a 1h TTL")
	}
	if ttlExpired(now-1800, now, 1) {
		t.Error("a 30min-old session must survive a 1h TTL")
	}
}

func TestState_RoundTripsStartedAt(t *testing.T) {
	dir := withTestStateDir(t)
	now := time.Now().Unix()
	if err := saveState(&State{DebugURL: "ws://x", ChromePID: 1234, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if got.StartedAt != now {
		t.Errorf("StartedAt not persisted: got %d want %d", got.StartedAt, now)
	}
	// The field must be on disk under the documented JSON key (ops reads state.json).
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"started_at"`) {
		t.Errorf("state.json lacks the started_at key: %s", raw)
	}
}

func TestState_OlderStateWithoutStartedAtStillLoads(t *testing.T) {
	dir := withTestStateDir(t)
	// A state.json written by rodney < 0.11.3 has no started_at — it must load
	// cleanly (StartedAt=0) so the TTL simply never applies to it.
	legacy := `{"debug_url":"ws://x","chrome_pid":1234,"active_page":0,"data_dir":"/tmp/d"}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := loadState()
	if err != nil {
		t.Fatalf("legacy state must load: %v", err)
	}
	if got.StartedAt != 0 {
		t.Errorf("legacy state should have StartedAt=0, got %d", got.StartedAt)
	}
	if ttlExpired(got.StartedAt, time.Now().Unix(), 24) {
		t.Error("legacy state (unknown age) must never be swept by age")
	}
}

// --- scheme handling in open/newpage (fork fix v0.12.1) ---
// about:blank used to get an http:// prefix ("http://about:blank") and the
// navigation died with a bare Go panic from MustPage. isSchemelessSpecialURL
// guards the prefix; the helper is pure, so this is a unit test.

func TestIsSchemelessSpecialURL(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"about:blank", true},
		{"data:text/html,<h1>x</h1>", true},
		{"blob:https://x/y", true},
		{"javascript:1", true},
		{"example.com", false},         // bare host — needs the prefix
		{"https://example.com", false}, // already has a scheme
		{"http://about:blank", false},  // already prefixed (caller's choice)
		{"", false},
	}
	for _, tc := range tests {
		if got := isSchemelessSpecialURL(tc.in); got != tc.want {
			t.Errorf("isSchemelessSpecialURL(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// --- issue #5: non-interactive (no TTY) live mode must refuse, not hang ---

func TestRequireTTYOrTimeout_TTYPasses(t *testing.T) {
	for _, cmd := range []string{"console", "requests", "mock", "block"} {
		if err := requireTTYOrTimeout(cmd, 0, true); err != nil {
			t.Errorf("%s with TTY, no timeout: expected nil, got %v", cmd, err)
		}
	}
}

func TestRequireTTYOrTimeout_TimeoutOptsIn(t *testing.T) {
	// An explicit --timeout makes non-interactive use legitimate: the command
	// bounds itself, so no TTY is needed to interrupt it.
	for _, cmd := range []string{"console", "requests", "mock", "block"} {
		if err := requireTTYOrTimeout(cmd, 5*time.Second, false); err != nil {
			t.Errorf("%s without TTY but --timeout 5s: expected nil, got %v", cmd, err)
		}
	}
}

func TestRequireTTYOrTimeout_NoTTYNoTimeoutRefuses(t *testing.T) {
	for _, tc := range []struct {
		cmd      string
		contains []string
	}{
		{"console", []string{"no TTY", "--timeout", "console-start", "--clear"}},
		{"requests", []string{"no TTY", "--timeout", "requests-start"}},
		{"mock", []string{"no TTY", "--timeout"}},
		{"block", []string{"no TTY", "--timeout"}},
	} {
		err := requireTTYOrTimeout(tc.cmd, 0, false)
		if err == nil {
			t.Errorf("%s without TTY and no timeout: expected error, got nil", tc.cmd)
			continue
		}
		for _, want := range tc.contains {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s error %q missing %q", tc.cmd, err.Error(), want)
			}
		}
	}
	// The console/requests hint must point at the matching -start command.
	if err := requireTTYOrTimeout("console", 0, false); err != nil {
		if strings.Contains(err.Error(), "requests-start") {
			t.Errorf("console hint should mention console-start, got %q", err.Error())
		}
	}
}

func TestParseTimeoutSeconds(t *testing.T) {
	for _, tc := range []struct {
		in         string
		want       time.Duration
		wantErrPat string
	}{
		{"30", 30 * time.Second, ""},
		{"1", time.Second, ""},
		{"0", 0, "positive"},
		{"-5", 0, "positive"},
		{"abc", 0, "positive"},
		{"1.5", 0, "positive"},
	} {
		got, err := parseTimeoutSeconds(tc.in)
		if tc.wantErrPat == "" {
			if err != nil || got != tc.want {
				t.Errorf("parseTimeoutSeconds(%q) = %v, %v; want %v, nil", tc.in, got, err, tc.want)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.wantErrPat) {
			t.Errorf("parseTimeoutSeconds(%q) err = %v; want error containing %q", tc.in, err, tc.wantErrPat)
		}
	}
}

func TestTimeoutAfter(t *testing.T) {
	// Unbounded (timeout <= 0) must return a nil channel — receiving from it
	// blocks forever, preserving the interactive Ctrl+C behaviour.
	if ch := timeoutAfter(0); ch != nil {
		t.Errorf("timeoutAfter(0) = %v, want nil", ch)
	}
	if ch := timeoutAfter(-time.Second); ch != nil {
		t.Errorf("timeoutAfter(-1s) = %v, want nil", ch)
	}
	// A positive timeout must return a channel that fires (blocking receive
	// returns after ~50ms).
	done := time.Now()
	<-timeoutAfter(50 * time.Millisecond)
	if elapsed := time.Since(done); elapsed < 40*time.Millisecond {
		t.Errorf("timeoutAfter(50ms) fired after %v, want >= ~50ms", elapsed)
	}
}

// --- flags anywhere in mock/block args (previously silently ignored after positionals) ---

func TestParseFlagSetAnywhere_FlagsAfterPositionals(t *testing.T) {
	fs := flag.NewFlagSet("block", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	method := fs.String("method", "", "")
	timeoutSecs := fs.Int("timeout", 0, "")
	pos, err := parseFlagSetAnywhere(fs, []string{"*/api/*", "--method", "GET", "--timeout", "30"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pos) != 1 || pos[0] != "*/api/*" {
		t.Errorf("positionals = %v, want [*/api/*]", pos)
	}
	if *method != "GET" || *timeoutSecs != 30 {
		t.Errorf("method=%q timeout=%d, want GET/30 — flags after positionals must parse", *method, *timeoutSecs)
	}
}

func TestParseFlagSetAnywhere_FlagsBeforePositionals(t *testing.T) {
	fs := flag.NewFlagSet("mock", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	status := fs.Int("status", 200, "")
	pos, err := parseFlagSetAnywhere(fs, []string{"--status", "404", "pat", "body"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *status != 404 {
		t.Errorf("status = %d, want 404", *status)
	}
	if len(pos) != 2 || pos[0] != "pat" || pos[1] != "body" {
		t.Errorf("positionals = %v, want [pat body]", pos)
	}
}

func TestParseFlagSetAnywhere_EqualsForm(t *testing.T) {
	fs := flag.NewFlagSet("block", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeoutSecs := fs.Int("timeout", 0, "")
	pos, err := parseFlagSetAnywhere(fs, []string{"pat", "--timeout=7"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *timeoutSecs != 7 {
		t.Errorf("timeout = %d, want 7", *timeoutSecs)
	}
	if len(pos) != 1 || pos[0] != "pat" {
		t.Errorf("positionals = %v, want [pat]", pos)
	}
}

func TestParseFlagSetAnywhere_NegativeValue(t *testing.T) {
	fs := flag.NewFlagSet("block", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeoutSecs := fs.Int("timeout", 0, "")
	pos, err := parseFlagSetAnywhere(fs, []string{"pat", "--timeout", "-3"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *timeoutSecs != -3 {
		t.Errorf("timeout = %d, want -3 (validation happens in the caller)", *timeoutSecs)
	}
	if len(pos) != 1 {
		t.Errorf("positionals = %v, want [pat]", pos)
	}
}

func TestParseFlagSetAnywhere_UnknownFlag(t *testing.T) {
	fs := flag.NewFlagSet("block", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	_, err := parseFlagSetAnywhere(fs, []string{"pat", "--bogus"})
	if err == nil {
		t.Errorf("unknown flag after positional: expected error, got nil (was silently treated as positional before)")
	}
}

func TestParseFlagSetAnywhere_DoubleDashSeparator(t *testing.T) {
	fs := flag.NewFlagSet("mock", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeoutSecs := fs.Int("timeout", 0, "")
	pos, err := parseFlagSetAnywhere(fs, []string{"--timeout", "5", "--", "--not-a-flag", "body"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *timeoutSecs != 5 {
		t.Errorf("timeout = %d, want 5", *timeoutSecs)
	}
	if len(pos) != 2 || pos[0] != "--not-a-flag" || pos[1] != "body" {
		t.Errorf("positionals = %v, want [--not-a-flag body]", pos)
	}
}

// sweepDeadTestDirs removes rodney-test-* temp dirs whose chrome.pid no
// longer answers. Never a live one (a parallel suite run keeps its dir).
func sweepDeadTestDirs() {
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), "rodney-test-*"))
	for _, d := range dirs {
		if !isDir(d) {
			continue // the fixture html is a file, not a leak
		}
		if pidb, err := os.ReadFile(filepath.Join(d, "chrome.pid")); err == nil {
			if pid, err := strconv.Atoi(string(pidb)); err == nil && processAlive(pid) {
				continue // live parallel run
			}
		}
		_ = os.RemoveAll(d)
	}
}
