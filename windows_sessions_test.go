package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSessions_ListDistinguishesAliveAndDead: a dir with a live PID in
// state.json reports alive; a dir without state.json reports dead and
// data-bearing; the default global ~/.rodney state is not a session.
func TestSessions_ListDistinguishesAliveAndDead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".rodney-sessions")
	mk := func(name string, pid int) string {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(d, "chrome-data"), 0755); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			st := State{ChromePID: pid, StartedAt: time.Now().Add(-3 * time.Minute).Unix()}
			b, _ := json.Marshal(st)
			if err := os.WriteFile(filepath.Join(d, "state.json"), b, 0644); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	mk("live", os.Getpid()) // this test process is a perfectly alive PID
	mk("gone", 0)
	mk("stale-pid", 2147483646) // PID out of range → dead

	list := listSessions()
	if len(list) != 3 {
		t.Fatalf("want 3 sessions, got %d: %+v", len(list), list)
	}
	byName := map[string]sessionInfo{}
	for _, si := range list {
		byName[si.Name] = si
	}
	if !byName["live"].Alive || byName["live"].PID != os.Getpid() {
		t.Errorf("live: want alive pid %d, got %+v", os.Getpid(), byName["live"])
	}
	if byName["live"].Age < 2*time.Minute {
		t.Errorf("live age should be ~3m, got %s", byName["live"].Age)
	}
	if byName["gone"].Alive || !byName["gone"].HasData {
		t.Errorf("gone: want dead + data, got %+v", byName["gone"])
	}
	if byName["stale-pid"].Alive {
		t.Errorf("stale-pid: want dead, got %+v", byName["stale-pid"])
	}
	if got := len(liveSessionStates()); got != 1 {
		t.Errorf("liveSessionStates: want 1, got %d", got)
	}
}

// TestSessions_PruneRemovesOnlyDead: prune deletes dead dirs and never the
// one whose PID answers.
func TestSessions_PruneRemovesOnlyDead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".rodney-sessions")
	for _, n := range []string{"alive", "dead"} {
		d := filepath.Join(root, n)
		_ = os.MkdirAll(d, 0755)
		pid := 0
		if n == "alive" {
			pid = os.Getpid()
		}
		b, _ := json.Marshal(State{ChromePID: pid})
		_ = os.WriteFile(filepath.Join(d, "state.json"), b, 0644)
	}
	cmdSessions([]string{"prune"})
	if _, err := os.Stat(filepath.Join(root, "dead")); !os.IsNotExist(err) {
		t.Errorf("dead dir should be gone")
	}
	if _, err := os.Stat(filepath.Join(root, "alive")); err != nil {
		t.Errorf("alive dir must survive prune: %v", err)
	}
}

// TestWatch_NoSessionFails: watch/unwatch on a state-less HOME fail loudly
// (not silently succeed) — a script must know there was nothing to show.
func TestWatch_NoSessionFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := watchWindowState(true); err == nil || err.Error() != "no active browser session" {
		t.Errorf("want 'no active browser session', got %v", err)
	}
	if err := watchWindowState(false); err == nil {
		t.Errorf("unwatch without session must fail")
	}
}

// TestResolveSessionName: --session beats RODNEY_SESSION; env alone routes;
// neither → "" (the shared global browser, the thing agents should avoid).
func TestResolveSessionName(t *testing.T) {
	t.Setenv("RODNEY_SESSION", "from-env")
	if got := resolveSessionName("from-flag"); got != "from-flag" {
		t.Errorf("flag must win, got %q", got)
	}
	if got := resolveSessionName(""); got != "from-env" {
		t.Errorf("env must be the default, got %q", got)
	}
	t.Setenv("RODNEY_SESSION", "")
	if got := resolveSessionName(""); got != "" {
		t.Errorf("no flag, no env → global, got %q", got)
	}
}

// TestPruneDeadSessionDirs_IsPureAndSafe: the GC helper removes dead dirs,
// never live ones, returns the count — and cmdStart calls it (the "next
// start is the natural collection point" rule, same as sweepOrphans).
func TestPruneDeadSessionDirs_IsPureAndSafe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".rodney-sessions")
	for _, n := range []string{"alive", "dead-a", "dead-b"} {
		d := filepath.Join(root, n)
		_ = os.MkdirAll(filepath.Join(d, "chrome-data"), 0755)
		pid := 0
		if n == "alive" {
			pid = os.Getpid()
		}
		b, _ := json.Marshal(State{ChromePID: pid})
		_ = os.WriteFile(filepath.Join(d, "state.json"), b, 0644)
	}
	if got := pruneDeadSessionDirs(); got != 2 {
		t.Errorf("want 2 pruned, got %d", got)
	}
	if _, err := os.Stat(filepath.Join(root, "dead-a")); !os.IsNotExist(err) {
		t.Errorf("dead-a must be gone")
	}
	if _, err := os.Stat(filepath.Join(root, "alive")); err != nil {
		t.Errorf("alive must survive: %v", err)
	}
	if got := pruneDeadSessionDirs(); got != 0 {
		t.Errorf("idempotent: second run must prune 0, got %d", got)
	}
	// cmdStart must call it — the structural half of the rule
	src, _ := os.ReadFile("main.go")
	startFn := string(src[strings.Index(string(src), "func cmdStart("):])
	startFn = startFn[:strings.Index(startFn, "\nfunc ")]
	iSweep, iPrune := strings.Index(startFn, "sweepOrphans()"), strings.Index(startFn, "pruneDeadSessionDirs()")
	if iSweep < 0 || iPrune < 0 || iPrune < iSweep {
		t.Errorf("cmdStart must call pruneDeadSessionDirs() after sweepOrphans() (sweep@%d prune@%d)", iSweep, iPrune)
	}
}
