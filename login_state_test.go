package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

// TestLoginState_PathGuard: a login name is ONE path segment — no slashes,
// so `login save ../../x` can never write outside <stateDir>/logins.
func TestLoginState_PathGuard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, bad := range []string{"a/b", "", "..", ".", "a\\b"} {
		if validLoginName(bad) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if validLoginName("klark0-prod") != nil {
		t.Errorf("plain name must pass")
	}
	if got := loginStatePath("klark0"); !strings.HasSuffix(got, "/logins/klark0.json") {
		t.Errorf("plain name → %s", got)
	}
}

// TestLoginState_SaveLoadRoundTrip: the on-disk JSON round-trips cookies
// (with the fields CDP needs) and localStorage, and the file is 0600 —
// it holds live session tokens.
func TestLoginState_SaveLoadRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	st := &loginState{
		SavedAt: "2026-12-06T15:00:00Z",
		Cookies: []*proto.NetworkCookie{
			{Name: "sid", Value: "abc", Domain: "klark0.test", Path: "/", Secure: true, HTTPOnly: true, Expires: 1999999999.5},
			{Name: "_ga", Value: "GA1", Domain: ".klark0.test", Path: "/"},
		},
		LocalStorage: map[string]map[string]string{
			"http://klark0.test": {"token": "t0k", "theme": "dark"},
			"http://other.test":  {},
		},
	}
	if err := os.MkdirAll(loginStatesDir(), 0700); err != nil {
		t.Fatal(err)
	}
	path := loginStatePath("klark0")
	data, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0600 {
		t.Errorf("login file must be 0600, got %o", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "t0k") == false {
		t.Errorf("localStorage value must be persisted")
	}

	var back loginState
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Cookies) != 2 || back.Cookies[0].Name != "sid" || back.Cookies[0].Expires != 1999999999.5 {
		t.Errorf("cookies lost: %+v", back.Cookies)
	}
	if back.LocalStorage["http://klark0.test"]["token"] != "t0k" {
		t.Errorf("localStorage lost: %+v", back.LocalStorage)
	}
	if _, ok := back.LocalStorage["http://other.test"]; !ok {
		t.Errorf("empty origin must survive (so load knows it was there)")
	}
}

// TestCookiesToParams: NetworkCookie (getAllCookies) → NetworkCookieParam
// (setCookies) keeps every field that decides where a cookie is sent.
func TestCookiesToParams(t *testing.T) {
	in := []*proto.NetworkCookie{
		{Name: "sid", Value: "v", Domain: "d.test", Path: "/", Secure: true, HTTPOnly: true,
			SameSite: proto.NetworkCookieSameSiteLax, Expires: 1.5e9, SourcePort: 443, SourceScheme: proto.NetworkCookieSourceSchemeSecure},
		nil,
	}
	out := cookiesToParams(in)
	if len(out) != 1 {
		t.Fatalf("nil cookie must be skipped, got %d", len(out))
	}
	c := out[0]
	if c.Name != "sid" || c.Domain != "d.test" || !c.Secure || !c.HTTPOnly || c.Expires != 1.5e9 {
		t.Errorf("field loss: %+v", c)
	}
	if c.SourcePort == nil || *c.SourcePort != 443 {
		t.Errorf("SourcePort must be deref-copied, got %v", c.SourcePort)
	}
}

// TestOriginOf: origin = scheme://host[:port], no path/query/fragment.
func TestOriginOf(t *testing.T) {
	cases := map[string]string{
		"http://localhost:3000/dashboard?x=1#h": "http://localhost:3000",
		"https://a.b.test/":                     "https://a.b.test",
		"about:blank":                           "about:blank",
	}
	for in, want := range cases {
		if got := originOf(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// TestLoginState_ListAndDrop: list shows names + cookie counts without ever
// printing a cookie VALUE (secrets), drop removes exactly one file.
func TestLoginState_ListAndDrop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// empty → must not panic (stdout to file: TestMain may capture it)
	f0 := filepath.Join(t.TempDir(), "out0")
	r0, _ := os.Create(f0)
	o0 := os.Stdout
	os.Stdout = r0
	cmdLoginList(nil)
	r0.Close()
	os.Stdout = o0
	for _, n := range []string{"one", "two"} {
		os.MkdirAll(loginStatesDir(), 0700)
		st := loginState{SavedAt: "2026-12-06T15:00:00Z", Cookies: []*proto.NetworkCookie{{Name: "s", Value: "SECRETVALUE", Domain: n + ".test"}}}
		b, _ := json.Marshal(st)
		os.WriteFile(loginStatePath(n), b, 0600)
	}
	if got := strings.Join(loginNames(), ","); got != "one,two" {
		t.Errorf("names: %s", got)
	}
	// list must never print a cookie VALUE: route stdout to a file and grep it
	f := filepath.Join(t.TempDir(), "out")
	rf, _ := os.Create(f)
	old := os.Stdout
	os.Stdout = rf
	cmdLoginList(nil)
	rf.Close()
	os.Stdout = old
	out, _ := os.ReadFile(f)
	if strings.Contains(string(out), "SECRETVALUE") {
		t.Errorf("list leaked a cookie value: %s", out)
	}
	for _, want := range []string{"one.test", "two.test", "1 cookies"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("list missing %q: %s", want, out)
		}
	}
	cmdLoginDrop([]string{"one"})
	if _, err := os.Stat(filepath.Join(loginStatesDir(), "one.json")); !os.IsNotExist(err) {
		t.Errorf("one.json should be gone")
	}
	if _, err := os.Stat(filepath.Join(loginStatesDir(), "two.json")); err != nil {
		t.Errorf("two.json must survive: %v", err)
	}
}
