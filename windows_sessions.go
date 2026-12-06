package main

// Windows & sessions (fork skale).
//
// macOS app-mode headless (see cmdStart): the TAL protection is a REAL window,
// and a real window on a real screen is exactly what disturbs the user when
// agents run rodney all day. Offscreen parking is NOT reliable on macOS — the
// window manager clamps --window-position and Browser.setWindowBounds left/top
// (-32000 lands at -460, verified 2026-12-06) — so the hidden state is
// MINIMIZED: the window exists (TAL-safe), lives in the Dock, takes no screen
// and no focus. "watch" restores it to normal on screen; "unwatch" minimizes
// again. Both work on a RUNNING session — "I want to look" is a runtime
// decision, never a launch flag.
//
// Windows/Linux keep plain --headless (no TAL problem there), so these
// commands report "no window" instead of failing: a script calling
// `rodney unwatch` must not break in CI.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// watchWindowState sets the window of the session's active page and prints
// what happened. show=true → normal (on screen), show=false → minimized.
func watchWindowState(show bool) error {
	s, err := loadState()
	if err != nil {
		return fmt.Errorf("no active browser session")
	}
	browser, err := connectBrowser(s)
	if err != nil {
		return fmt.Errorf("browser not responding (PID %d, state may be stale)", s.ChromePID)
	}
	page, err := getActivePage(browser, s)
	if err != nil {
		return fmt.Errorf("no active page to show")
	}
	state := proto.BrowserWindowStateMinimized
	verb := "hidden (minimized)"
	if show {
		state = proto.BrowserWindowStateNormal
		verb = "on screen"
	}
	if err := page.SetWindow(&proto.BrowserBounds{WindowState: state}); err != nil {
		// plain --headless (CI, linux, windows): there is no window to show
		if strings.Contains(err.Error(), "window") || strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("this session has no window (plain headless) — start with rodney start on macOS, or --show")
		}
		return err
	}
	fmt.Printf("Window %s\n", verb)
	return nil
}

func cmdWatch(args []string) {
	if err := watchWindowState(true); err != nil {
		fatal("%v", err)
	}
}

func cmdUnwatch(args []string) {
	if err := watchWindowState(false); err != nil {
		fatal("%v", err)
	}
}

// sessionInfo is one row of `rodney sessions`.
type sessionInfo struct {
	Name    string
	Alive   bool
	PID     int
	Age     time.Duration
	HasData bool // chrome-data dir exists (a dead session with data is GC-able)
	Dir     string
}

// liveSessionStates returns state.json of every named session whose Chrome
// PID is still alive. Used by the start cap (counts LIVE sessions, not dirs)
// and by `rodney sessions`.
func liveSessionStates() map[string]*State {
	out := map[string]*State{}
	home, _ := os.UserHomeDir()
	dirs, _ := filepath.Glob(filepath.Join(home, ".rodney-sessions", "*"))
	for _, d := range dirs {
		sp := filepath.Join(d, "state.json")
		data, err := os.ReadFile(sp)
		if err != nil {
			continue
		}
		var st State
		if err := json.Unmarshal(data, &st); err != nil {
			continue
		}
		if processAlive(st.ChromePID) {
			out[filepath.Base(d)] = &st
		}
	}
	return out
}

// listSessions is the data behind `rodney sessions`: every session dir with
// liveness, PID, age, and whether it still has a chrome-data dir.
func listSessions() []sessionInfo {
	home, _ := os.UserHomeDir()
	dirs, _ := filepath.Glob(filepath.Join(home, ".rodney-sessions", "*"))
	var out []sessionInfo
	for _, d := range dirs {
		if !isDir(d) {
			continue
		}
		si := sessionInfo{Name: filepath.Base(d), Dir: d}
		if data, err := os.ReadFile(filepath.Join(d, "state.json")); err == nil {
			var st State
			if json.Unmarshal(data, &st) == nil {
				si.PID = st.ChromePID
				si.Alive = processAlive(st.ChromePID)
				if st.StartedAt > 0 {
					si.Age = time.Since(time.Unix(st.StartedAt, 0)).Round(time.Minute)
				}
			}
		}
		_, err := os.Stat(filepath.Join(d, "chrome-data"))
		si.HasData = err == nil
		out = append(out, si)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func cmdSessions(args []string) {
	// `rodney sessions prune` removes dirs of DEAD sessions (never a live one).
	if len(args) > 0 && args[0] == "prune" {
		fmt.Printf("Pruned %d dead session dir(s)\n", pruneDeadSessionDirs())
		return
	}
	list := listSessions()
	live := 0
	for _, si := range list {
		status := "dead"
		if si.Alive {
			status = fmt.Sprintf("alive pid %d", si.PID)
			live++
		}
		data := ""
		if si.HasData {
			data = " (has chrome-data)"
		}
		age := ""
		if si.Alive && si.Age > 0 {
			age = fmt.Sprintf(" up %s", si.Age)
		}
		fmt.Printf("%-16s %s%s%s\n", si.Name, status, age, data)
	}
	fmt.Printf("\n%d session(s), %d alive\n", len(list), live)
	if len(list) > live {
		fmt.Println("prune dead dirs: rodney sessions prune")
	}
}

// processAlive reports whether a Chrome PID still answers signal 0 (same
// probe the orphan sweeps in main.go use).
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	return err == nil && proc.Signal(syscall.Signal(0)) == nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// minimizeLaunchedWindow minimizes the first page's window of a freshly
// launched browser (macOS app-mode). Called from cmdStart right after the
// state is saved; the browser is addressed by its debug URL because the
// normal state path is not yet usable for every scope at that point.
func minimizeLaunchedWindow(debugURL string) error {
	browser := rod.New().ControlURL(debugURL)
	if err := browser.Connect(); err != nil {
		return err
	}
	// No close here on purpose: Browser.Close()/MustClose() is CDP
	// Browser.close = Chrome QUITS (a probe session died at t+1s), and
	// Client() is a setter, not a getter. The socket dies with the rodney
	// process; Chrome is Leakless(false) and stays. Same pattern as cmdStatus.
	pages, err := browser.Pages()
	if err != nil || len(pages) == 0 {
		return fmt.Errorf("no page yet")
	}
	min := proto.BrowserWindowStateMinimized
	if err := pages[0].SetWindow(&proto.BrowserBounds{WindowState: min}); err != nil {
		return err
	}
	return nil
}

// pruneDeadSessionDirs removes session dirs whose Chrome PID no longer
// answers — never a live one. Called by `sessions prune` and by every
// `start` (the natural GC point, same as sweepOrphans). Returns the count.
func pruneDeadSessionDirs() int {
	removed := 0
	for _, si := range listSessions() {
		if si.Alive {
			continue
		}
		if err := os.RemoveAll(si.Dir); err == nil {
			removed++
		}
	}
	return removed
}
