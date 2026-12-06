package main

// Login state: save / restore cookies + localStorage of a session (fork skale).
//
// A session's chrome-data profile already persists cookies across `stop`,
// but that state is bound to one machine and one profile dir. Agents need a
// portable, named artifact: "log in once, reuse everywhere" — a CI box, a
// second Mac, a fresh --incognito run. This is the agent-browser `state
// save/load` idea in rodney's vocabulary: named files under
// <stateDir>/logins/<name>.json, never a path the caller has to spell out.
//
// Stored per state: the cookies of every visited origin and the localStorage
// of every origin that has any (sessionStorage is per-tab by design — not
// portable, not saved). Secrets: the file holds live session tokens — written
// 0600, never printed, never logged.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// loginState is the on-disk form of a saved login.
type loginState struct {
	SavedAt      string                       `json:"saved_at"`
	Cookies      []*proto.NetworkCookie       `json:"cookies"`
	LocalStorage map[string]map[string]string `json:"local_storage,omitempty"` // origin → key → value
}

func loginStatesDir() string {
	return filepath.Join(stateDir(), "logins")
}

// validLoginName: a login name is ONE path segment — no separators, so
// `login save ../x` can never write outside <stateDir>/logins/.
func validLoginName(name string) error {
	if name == "" {
		return fmt.Errorf("login name is empty")
	}
	if strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return fmt.Errorf("login name must be a single path segment (got %q)", name)
	}
	return nil
}

func loginStatePath(name string) string {
	if err := validLoginName(name); err != nil {
		fatal("%v", err)
	}
	return filepath.Join(loginStatesDir(), name+".json")
}

// collectLoginState reads cookies (browser-wide) and localStorage of every
// open page origin from the RUNNING session.
func collectLoginState(browser *rod.Browser, s *State) (*loginState, error) {
	// Storage.getCookies (browser endpoint, browser-wide). Network.* is a PAGE
	// domain — calling it on the browser target fails with "wasn't found"
	// (found in the live probe). Storage.* is the right one for login state.
	cookies, err := proto.StorageGetCookies{}.Call(browser)
	if err != nil {
		return nil, fmt.Errorf("cookies: %w", err)
	}
	st := &loginState{
		SavedAt:      time.Now().UTC().Format(time.RFC3339),
		Cookies:      cookies.Cookies,
		LocalStorage: map[string]map[string]string{},
	}
	pages, _ := browser.Pages()
	seen := map[string]bool{}
	for _, p := range pages {
		info, err := p.Info()
		if err != nil || info == nil || seen[info.URL] {
			continue
		}
		seen[info.URL] = true
		origin := originOf(info.URL)
		if _, done := st.LocalStorage[origin]; done {
			continue
		}
		res, err := p.Eval(`() => {
			const out = {};
			for (let i = 0; i < localStorage.length; i++) {
				const k = localStorage.key(i);
				out[k] = localStorage.getItem(k);
			}
			return out;
		}`)
		if err != nil {
			continue // a page that refuses eval (chrome://, about:) just has no storage
		}
		kv := map[string]string{}
		for k, v := range res.Value.Map() {
			kv[k] = v.Str()
		}
		if len(kv) > 0 {
			st.LocalStorage[origin] = kv
		}
	}
	_ = s
	return st, nil
}

func originOf(rawURL string) string {
	if i := strings.Index(rawURL, "://"); i >= 0 {
		rest := rawURL[i+3:]
		if j := strings.IndexAny(rest, "/?#"); j >= 0 {
			rest = rest[:j]
		}
		return rawURL[:i+3] + rest
	}
	return rawURL
}

// applyLoginState pushes cookies into the browser, then writes localStorage
// per origin by opening a page on that origin (storage is origin-bound: it
// can only be touched from a document of that origin). Pages opened here are
// closed again; the active page is restored.
func applyLoginState(browser *rod.Browser, st *loginState) error {
	if len(st.Cookies) > 0 {
		params := &proto.StorageSetCookies{Cookies: cookiesToParams(st.Cookies)}
		if err := params.Call(browser); err != nil {
			return fmt.Errorf("set cookies: %w", err)
		}
	}
	origins := make([]string, 0, len(st.LocalStorage))
	for o := range st.LocalStorage {
		origins = append(origins, o)
	}
	sort.Strings(origins)
	for _, origin := range origins {
		kv := st.LocalStorage[origin]
		if len(kv) == 0 {
			continue
		}
		page, err := browser.Page(proto.TargetCreateTarget{URL: origin + "/"})
		if err != nil {
			continue
		}
		data, _ := json.Marshal(kv)
		_, err = page.Eval(fmt.Sprintf(`(kv) => { for (const [k, v] of Object.entries(kv)) localStorage.setItem(k, v); }`), json.RawMessage(data))
		_ = page.Close()
		if err != nil {
			return fmt.Errorf("localStorage %s: %w", origin, err)
		}
	}
	return nil
}

func cmdLoginSave(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney login save <name>")
	}
	s, err := loadState()
	if err != nil {
		fatal("no active browser session")
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("browser not responding (PID %d)", s.ChromePID)
	}
	st, err := collectLoginState(browser, s)
	if err != nil {
		fatal("%v", err)
	}
	if len(st.Cookies) == 0 {
		fatal("no cookies in this session — log in first")
	}
	if err := os.MkdirAll(loginStatesDir(), 0700); err != nil {
		fatal("%v", err)
	}
	path := loginStatePath(args[0])
	data, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(path, data, 0600); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("Saved login %q: %d cookies, %d origin(s) with localStorage → %s\n",
		args[0], len(st.Cookies), len(st.LocalStorage), path)
}

func cmdLoginLoad(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney login load <name>")
	}
	data, err := os.ReadFile(loginStatePath(args[0]))
	if err != nil {
		fatal("no such login: %s (saved: %s)", args[0], strings.Join(loginNames(), ", "))
	}
	var st loginState
	if err := json.Unmarshal(data, &st); err != nil {
		fatal("corrupt login state: %v", err)
	}
	s, err := loadState()
	if err != nil {
		fatal("no active browser session")
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("browser not responding (PID %d)", s.ChromePID)
	}
	if err := applyLoginState(browser, &st); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("Loaded login %q (saved %s): %d cookies, %d origin(s)\n",
		args[0], st.SavedAt, len(st.Cookies), len(st.LocalStorage))
}

func loginNames() []string {
	entries, _ := filepath.Glob(filepath.Join(loginStatesDir(), "*.json"))
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(filepath.Base(e), ".json"))
	}
	sort.Strings(names)
	return names
}

func cmdLoginList(args []string) {
	names := loginNames()
	if len(names) == 0 {
		fmt.Printf("No saved logins (%s)\n", loginStatesDir())
		return
	}
	fmt.Printf("Saved logins (%s):\n", loginStatesDir())
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(loginStatesDir(), n+".json"))
		if err != nil {
			continue
		}
		var st loginState
		_ = json.Unmarshal(data, &st)
		domains := map[string]bool{}
		for _, c := range st.Cookies {
			domains[c.Domain] = true
		}
		ds := make([]string, 0, len(domains))
		for d := range domains {
			ds = append(ds, d)
		}
		sort.Strings(ds)
		if len(ds) > 3 {
			ds = append(ds[:3], fmt.Sprintf("+%d", len(domains)-3))
		}
		ls := ""
		if len(st.LocalStorage) > 0 {
			ls = fmt.Sprintf("  %d origin(s) localStorage", len(st.LocalStorage))
		}
		fmt.Printf("  %-20s %s  %3d cookies  %s%s\n", n, st.SavedAt[:10], len(st.Cookies), strings.Join(ds, " "), ls)
	}
}

func cmdLoginDrop(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney login drop <name>")
	}
	path := loginStatePath(args[0])
	if _, err := os.Stat(path); err != nil {
		fatal("no such login: %s", args[0])
	}
	if err := os.Remove(path); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("Dropped login %q\n", args[0])
}

// cookiesToParams maps what Network.getAllCookies returns to what
// Network.setCookies accepts (CDP uses two different cookie shapes).
func cookiesToParams(in []*proto.NetworkCookie) []*proto.NetworkCookieParam {
	out := make([]*proto.NetworkCookieParam, 0, len(in))
	for _, c := range in {
		if c == nil {
			continue
		}
		port := c.SourcePort
		out = append(out, &proto.NetworkCookieParam{
			Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Secure: c.Secure, HTTPOnly: c.HTTPOnly, SameSite: c.SameSite,
			Expires: c.Expires, Priority: c.Priority, SameParty: c.SameParty,
			SourceScheme: c.SourceScheme, SourcePort: &port, PartitionKey: c.PartitionKey,
		})
	}
	return out
}

// cmdLogin dispatches the login subcommands. Kept as one command (not four)
// so `rodney login` alone prints the usage and the help registry stays small.
func cmdLogin(args []string) {
	if len(args) == 0 {
		fatal("usage: rodney login save|load|list|drop <name>")
	}
	switch args[0] {
	case "save":
		cmdLoginSave(args[1:])
	case "load":
		cmdLoginLoad(args[1:])
	case "list", "ls":
		cmdLoginList(args[1:])
	case "drop", "rm":
		cmdLoginDrop(args[1:])
	default:
		fatal("unknown login subcommand %q (save|load|list|drop)", args[0])
	}
}
