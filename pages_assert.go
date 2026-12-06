// Pages + assertions (fork skale): pages/page/newpage/closepage and the
// exit-code checks exists/count/visible/assert — the CI half of rodney ("Using
// Rodney for checks" in the README). pageMatches is the pattern matcher that
// `pages <pattern>` and `page t:<id>` share. Extracted 1:1 from main.go.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	_ "image/jpeg"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

func pageMatches(url, title, q string) bool {
	if q == "" {
		return true
	}
	q = strings.ToLower(q)
	return strings.Contains(strings.ToLower(url), q) || strings.Contains(strings.ToLower(title), q)
}

func cmdPages(args []string) {
	asJSON := false
	pattern := ""
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		default:
			if pattern != "" {
				fatal("unexpected argument: %s\nusage: rodney pages [pattern] [--json]", a)
			}
			pattern = a
		}
	}
	s, err := loadState()
	if err != nil {
		fatal("%v", err)
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("%v", err)
	}
	pages, err := browser.Pages()
	if err != nil {
		fatal("failed to list pages: %v", err)
	}
	// pattern filter: URL/title substring — indices stay ORIGINAL so a
	// filtered row's [i] still works as `page <i>` / `closepage <i>`.
	type row struct {
		idx    int
		title  string
		url    string
		active bool
	}
	rows := make([]row, 0, len(pages))
	for i, p := range pages {
		info, _ := p.Info()
		r := row{idx: i, title: "", url: "", active: i == s.ActivePage}
		if info != nil {
			r.title, r.url = info.Title, info.URL
		}
		if pageMatches(r.url, r.title, pattern) {
			rows = append(rows, r)
		}
	}
	if asJSON {
		type pageInfo struct {
			Index  int    `json:"index"`
			Target string `json:"target"` // stable target ID, usable as `page t:<id>` / `closepage t:<id>`
			Title  string `json:"title"`
			URL    string `json:"url"`
			Active bool   `json:"active"`
		}
		list := make([]pageInfo, 0, len(rows))
		for _, r := range rows {
			list = append(list, pageInfo{Index: r.idx, Target: string(pages[r.idx].TargetID), Title: r.title, URL: r.url, Active: r.active})
		}
		b, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			fatal("failed to marshal pages: %v", err)
		}
		fmt.Println(string(b))
		return
	}
	for _, r := range rows {
		marker := " "
		if r.active {
			marker = "*"
		}
		if r.url != "" {
			fmt.Printf("%s [%d] (t:%s) %s - %s\n", marker, r.idx, pages[r.idx].TargetID, r.title, r.url)
		} else {
			fmt.Printf("%s [%d] (t:%s) (unknown)\n", marker, r.idx, pages[r.idx].TargetID)
		}
	}
}

func cmdPage(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney page <index|t:targetID|pattern>")
	}
	s, err := loadState()
	if err != nil {
		fatal("%v", err)
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("%v", err)
	}
	pages, err := browser.Pages()
	if err != nil {
		fatal("failed to list pages: %v", err)
	}
	// t:<targetID>: pin by the page's STABLE target ID — index-drift-proof for
	// parallel sessions (another session opening a page shifts every index).
	if strings.HasPrefix(args[0], "t:") {
		tid := proto.TargetTargetID(strings.TrimPrefix(args[0], "t:"))
		for i, p := range pages {
			if p.TargetID == tid {
				s.ActivePage = i
				if err := saveState(s); err != nil {
					fatal("failed to save state: %v", err)
				}
				info, _ := pages[i].Info()
				if info != nil {
					fmt.Printf("Switched to [%d] %s - %s\n", i, info.Title, info.URL)
				}
				return
			}
		}
		fatal("no page with target ID %s (list with: rodney pages)", tid)
	}
	idx, err := strconv.Atoi(args[0])
	if err != nil {
		// pattern: substring match against URL/title (case-insensitive) —
		// attach to the FIRST match; when several match, say so, so the agent
		// can list (`pages <pattern>`) and re-attach specifically.
		q := args[0]
		first, matches := -1, 0
		for i, p := range pages {
			info, _ := p.Info()
			u, ti := "", ""
			if info != nil {
				u, ti = info.URL, info.Title
			}
			if pageMatches(u, ti, q) {
				matches++
				if first < 0 {
					first = i
				}
			}
		}
		if first < 0 {
			fatal("no page matches %q (list with: rodney pages %s)", q, q)
		}
		s.ActivePage = first
		if err := saveState(s); err != nil {
			fatal("failed to save state: %v", err)
		}
		info, _ := pages[first].Info()
		if info != nil {
			fmt.Printf("Switched to [%d] %s - %s\n", first, info.Title, info.URL)
		}
		if matches > 1 {
			fmt.Printf("(%d more pages match %q — list with: rodney pages %s)\n", matches-1, q, q)
		}
		return
	}
	if idx < 0 || idx >= len(pages) {
		fatal("page index %d out of range (0-%d)", idx, len(pages)-1)
	}
	s.ActivePage = idx
	if err := saveState(s); err != nil {
		fatal("failed to save state: %v", err)
	}
	info, _ := pages[idx].Info()
	if info != nil {
		fmt.Printf("Switched to [%d] %s - %s\n", idx, info.Title, info.URL)
	}
}

func cmdNewPage(args []string) {
	s, err := loadState()
	if err != nil {
		fatal("%v", err)
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("%v", err)
	}

	url := ""
	if len(args) > 0 {
		url = args[0]
		if !strings.Contains(url, "://") && !isSchemelessSpecialURL(url) {
			url = "http://" + url
		}
	}

	var page *rod.Page
	if url != "" {
		page, err = browser.Page(proto.TargetCreateTarget{URL: url})
		if err != nil {
			fatal("%v", err)
		}
		page.MustWaitLoad()
	} else {
		page, err = browser.Page(proto.TargetCreateTarget{})
		if err != nil {
			fatal("failed to create page: %v", err)
		}
	}

	// Switch active to the new page
	pages, _ := browser.Pages()
	for i, p := range pages {
		if p.TargetID == page.TargetID {
			s.ActivePage = i
			break
		}
	}
	saveState(s)

	info, _ := page.Info()
	if info != nil {
		fmt.Printf("Opened [%d] %s\n", s.ActivePage, info.URL)
	}
}

func cmdClosePage(args []string) {
	s, err := loadState()
	if err != nil {
		fatal("%v", err)
	}
	browser, err := connectBrowser(s)
	if err != nil {
		fatal("%v", err)
	}
	pages, err := browser.Pages()
	if err != nil {
		fatal("failed to list pages: %v", err)
	}
	if len(pages) <= 1 {
		fatal("cannot close the last page")
	}

	idx := s.ActivePage
	if len(args) > 0 {
		// t:<targetID>: close by the page's STABLE target ID — drift-proof for
		// parallel sessions (indices shift when another session opens/closes pages).
		if strings.HasPrefix(args[0], "t:") {
			tid := proto.TargetTargetID(strings.TrimPrefix(args[0], "t:"))
			found := -1
			for i, p := range pages {
				if p.TargetID == tid {
					found = i
					break
				}
			}
			if found < 0 {
				fatal("no page with target ID %s (list with: rodney pages)", tid)
			}
			idx = found
		} else {
			idx, err = strconv.Atoi(args[0])
			if err != nil {
				fatal("invalid index: %v", err)
			}
		}
	}
	if idx < 0 || idx >= len(pages) {
		fatal("page index %d out of range", idx)
	}

	closedTarget := pages[idx].TargetID
	pages[idx].MustClose()

	// Adjust active page: if we closed the active page, fall back to an
	// adjacent one; if the active index shifted past the end, clamp it.
	if s.ActivePage == idx {
		if s.ActivePage >= len(pages)-1 {
			s.ActivePage = len(pages) - 2
		}
		if s.ActivePage < 0 {
			s.ActivePage = 0
		}
	} else if s.ActivePage > idx {
		// Active page was after the closed one — its index shifts down by one
		s.ActivePage--
	}
	saveState(s)
	fmt.Printf("Closed page %d (t:%s)\n", idx, closedTarget)
}

func cmdExists(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney exists <selector>")
	}
	_, _, page := withPage()
	var has bool
	var err error
	if strings.HasPrefix(args[0], "//") || strings.HasPrefix(args[0], "(") {
		els, e := pageEls(page, args[0])
		err = e
		has = len(els) > 0
	} else {
		has, _, err = page.Has(args[0])
	}
	if err != nil {
		fatal("query failed: %v", err)
	}
	if has {
		fmt.Println("true")
		os.Exit(0)
	} else {
		fmt.Println("false")
		os.Exit(1)
	}
}

func cmdCount(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney count <selector>")
	}
	_, _, page := withPage()
	els, err := pageEls(page, args[0])
	if err != nil {
		fatal("query failed: %v", err)
	}
	fmt.Println(len(els))
}

func cmdVisible(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney visible <selector>")
	}
	_, _, page := withPage()
	el, err := pageElShadow(page, args[0])
	if err != nil {
		fmt.Println("false")
		os.Exit(1)
	}
	visible, err := el.Visible()
	if err != nil {
		fmt.Println("false")
		os.Exit(1)
	}
	if visible {
		fmt.Println("true")
		os.Exit(0)
	} else {
		fmt.Println("false")
		os.Exit(1)
	}
}

// parseAssertArgs separates flags (--message/-m) from positional args.
// Returns (expression, expected, message). expected is nil for truthy mode.
func parseAssertArgs(args []string) (expr string, expected *string, message string) {
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--message", "-m":
			i++
			if i < len(args) {
				message = args[i]
			}
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) >= 1 {
		expr = positional[0]
	}
	if len(positional) >= 2 {
		expected = &positional[1]
	}
	return
}

// formatAssertFail builds the failure output line.
// For truthy failures expected is nil; for equality failures it points to the expected string.
func formatAssertFail(actual string, expected *string, message string) string {
	if expected != nil {
		// Equality mode
		detail := fmt.Sprintf("got %q, expected %q", actual, *expected)
		if message != "" {
			return fmt.Sprintf("fail: %s (%s)", message, detail)
		}
		return fmt.Sprintf("fail: %s", detail)
	}
	// Truthy mode
	if message != "" {
		return fmt.Sprintf("fail: %s (got %s)", message, actual)
	}
	return fmt.Sprintf("fail: got %s", actual)
}

func cmdAssert(args []string) {
	if len(args) < 1 {
		fatal("usage: rodney assert <js-expression> [expected] [--message msg]")
	}

	expr, expected, message := parseAssertArgs(args)
	if expr == "" {
		fatal("usage: rodney assert <js-expression> [expected] [--message msg]")
	}

	_, _, page := withPage()

	js := fmt.Sprintf(`() => { return (%s); }`, expr)
	result, err := page.Eval(js)
	if err != nil {
		fatal("JS error: %v", err)
	}

	// Format the result value as a string, matching the js command's output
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

	if expected != nil {
		// Equality mode: compare string representation to expected
		if actual == *expected {
			fmt.Println("pass")
			os.Exit(0)
		} else {
			fmt.Println(formatAssertFail(actual, expected, message))
			os.Exit(1)
		}
	} else {
		// Truthy mode: check if the JS value is truthy
		switch raw {
		case "false", "0", "null", "undefined", `""`:
			fmt.Println(formatAssertFail(actual, nil, message))
			os.Exit(1)
		default:
			fmt.Println("pass")
			os.Exit(0)
		}
	}
}

// Ignore SIGPIPE for piped output
func init() {
	signal.Ignore(syscall.SIGPIPE)
}
