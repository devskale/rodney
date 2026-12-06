# Rodney: Chrome automation from the command line

[![PyPI](https://img.shields.io/pypi/v/rodney.svg)](https://pypi.org/project/rodney/)
[![Changelog](https://img.shields.io/github/v/release/devskale/rodney?include_prereleases&label=changelog)](https://github.com/devskale/rodney/releases)
[![Tests](https://github.com/devskale/rodney/actions/workflows/test.yml/badge.svg)](https://github.com/devskale/rodney/actions/workflows/test.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](https://github.com/devskale/rodney/blob/main/LICENSE)

A Go CLI tool that drives a persistent headless Chrome instance using the [rod](https://github.com/go-rod/rod) browser automation library. Each command connects to the same long-running Chrome process, making it easy to script multi-step browser interactions from shell scripts or interactive use.

## Architecture

```
rodney start          →  launches Chrome (headless, persists after CLI exits)
                          saves WebSocket debug URL to ~/.rodney/state.json

rodney connect H:P    →  connects to an existing Chrome on a remote debug port
                          saves WebSocket debug URL to ~/.rodney/state.json

rodney open URL       →  connects to running Chrome via WebSocket
                          navigates the active tab, disconnects

rodney js EXPR        →  connects, evaluates JS, prints result, disconnects

rodney stop           →  connects and shuts down Chrome, cleans up state
```

Each CLI invocation is a short-lived process. Chrome runs independently and tabs persist between commands.

## Building

```bash
go build -o rodney .
```

Requires:
- Go 1.21+
- Google Chrome or Chromium installed (or set `ROD_CHROME_BIN=/path/to/chrome`)

## Usage

### Progressive help (agent-friendly)

Rodney's help is progressive — discover what you need layer by layer:

```bash
rodney --help              # Tier 0: compact overview, all commands grouped
rodney help <command>     # Tier 1: description, usage, flags, examples
rodney <command> --help   # same as above
rodney help --json        # Tier 2: full command registry as JSON
```

Unknown commands get a "did you mean" suggestion instead of a wall of help:

```
$ rodney pgae
unknown command: pgae
did you mean: page?
```

The JSON registry (`rodney help --json`) enumerates every command with group,
usage, description, flags, and examples — one call, machine-readable, for
scripts and agents that need to know what rodney can do.

### Start/stop the browser

```bash
rodney start              # Launch headless Chrome (hidden — see below)
rodney start --show       # Launch with visible browser window
rodney start --insecure   # Launch with TLS errors ignored (-k shorthand)
rodney connect host:9222  # Connect to existing Chrome on remote debug port
rodney status             # Show browser info and active page
rodney stop               # Shut down Chrome
rodney watch              # Bring the session's window on screen
rodney unwatch            # Hide it again (minimized)
rodney sessions           # List all named sessions (alive/dead, pid, age)
rodney sessions prune     # Remove dirs of dead sessions — never a live one
```

On macOS "headless" is a real window in app mode (the TAL protection — see
`main.go`), and that window starts **minimized**: it exists, lives in the Dock,
takes no screen and no focus, so agents running rodney all day never disturb
you. `watch` brings it back when you want to look — a runtime decision, not a
launch flag. Offscreen parking is NOT used: the macOS window manager clamps
`--window-position=-32000` to `-460`, verified 2026-12-06.

### Named sessions

```bash
rodney --session perf start            # own Chrome + own state (~/.rodney-sessions/perf/)
rodney --session perf open https://x   # every command takes --session first
rodney --session perf stop

export RODNEY_SESSION=perf             # or once per script / agent pane —
rodney start; rodney open https://x    # every call is routed, no flag needed
```

Parallel sessions never step on each other's active page or Chrome. Without
`--session` everything shares ONE global browser — two agents driving it
interfere, and one agent's `stop` kills the other's work. Agents should always
name their session. The cap (`RODNEY_MAX_SESSIONS`, default 6) counts LIVE
sessions, not dirs; `sessions prune` clears the dirs dead ones leave behind.

### Navigate

```bash
rodney open https://example.com    # Navigate to URL
rodney open example.com            # http:// prefix added automatically
rodney back                        # Go back
rodney forward                     # Go forward
rodney reload                      # Reload page
rodney reload --hard               # Reload bypassing cache
rodney clear-cache                 # Clear the browser cache
```

### Extract information

```bash
rodney url                    # Print current URL
rodney title                  # Print page title
rodney text "h1"              # Print text content of element
rodney html "div.content"     # Print outer HTML of element
rodney html                   # Print full page HTML
rodney attr "a#link" href     # Print attribute value
rodney pdf output.pdf         # Save page as PDF
```

### Run JavaScript

```bash
rodney js document.title                        # Evaluate expression
rodney js "1 + 2"                               # Math
rodney js 'document.querySelector("h1").textContent'  # DOM queries
rodney js '[1,2,3].map(x => x * 2)'            # Returns pretty-printed JSON
rodney js 'document.querySelectorAll("a").length'     # Count elements
```

The expression is automatically wrapped in `() => { return (expr); }`.

### Interact with elements

```bash
rodney click "button#submit"       # Click element
rodney input "#search" "query"     # Type into input field (sets .value, no key events)
rodney type "query"                # Type as REAL keyboard input into focused element
rodney press enter                 # Press key (enter, tab, escape, ...)
rodney press ctrl+a                # Key combo
rodney press shift tab             # Multiple keys
rodney clear "#search"             # Clear input field
rodney file "#upload" photo.png    # Set file on a file input
rodney file "#upload" -            # Set file from stdin
rodney download "a.pdf-link"       # Download href/src target to file
rodney download "a.pdf-link" -     # Download to stdout
rodney select "#dropdown" "value"  # Select dropdown by value
rodney submit "form#login"         # Submit a form
rodney hover ".menu-item"          # Hover over element
rodney focus "#email"              # Focus element
rodney scroll 0 600                # Scroll page down 600px (negative = up)
rodney scroll 0 600 --steps 10     # Smooth scroll in 10 steps (lazy loading)
rodney scroll-el "#footer"         # Scroll element into view
```

`input` sets the field's `.value` directly — fast, but no key events fire. Use `type` (after `focus`) or `press` when the page reacts to keyboard input (SPA validation, autocomplete, search-as-you-type).

### Wait for conditions

```bash
rodney wait ".loaded"       # Wait for element to appear and be visible
rodney waitload             # Wait for page load event
rodney waitstable           # Wait for DOM to stop changing
rodney waitidle             # Wait for network to be idle
rodney sleep 2.5            # Sleep for N seconds
```

### Screenshots

```bash
rodney screenshot                         # Save as screenshot.png
rodney screenshot page.png                # Save to specific file
rodney screenshot -w 1280 -h 720 out.png  # Set viewport width/height
rodney screenshot-el ".chart" chart.png   # Screenshot specific element
```

### Manage tabs

```bash
rodney pages                    # List all tabs (* marks active)
rodney pages --json             # Machine-readable: index, target, title, url, active
rodney newpage https://...      # Open URL in new tab
rodney page 1                   # Switch to tab by index
rodney page t:ABC123            # Switch by stable target ID (drift-proof)
rodney closepage 1               # Close tab by index
rodney closepage t:ABC123       # Close by target ID (drift-proof)
rodney closepage                 # Close active tab
```

Target IDs (`t:...`) are stable across page open/close in parallel sessions — indices shift when another session opens or closes pages, target IDs never do. Get them from `rodney pages` / `rodney pages --json`.

### Query elements

```bash
rodney exists ".loading"    # Exit 0 if exists, exit 1 if not
rodney count "li.item"      # Print number of matching elements
rodney visible "#modal"     # Exit 0 if visible, exit 1 if not
rodney assert 'document.title' 'Home'  # Exit 0 if equal, exit 1 if not
rodney assert 'document.querySelector("h1") !== null'  # Exit 0 if truthy
```

### Accessibility testing

```bash
rodney ax-tree                           # Dump full accessibility tree
rodney ax-tree --depth 3                 # Limit tree depth
rodney ax-tree --json                    # Output as JSON

rodney ax-find --role button             # Find all buttons
rodney ax-find --name "Submit"           # Find by accessible name
rodney ax-find --role link --name "Home" # Combine filters
rodney ax-find --role button --json      # Output as JSON

rodney ax-node "#submit-btn"             # Inspect element's a11y properties
rodney ax-node "h1" --json               # Output as JSON
```

These commands use Chrome's [Accessibility CDP domain](https://chromedevtools.github.io/devtools-protocol/tot/Accessibility/) to expose what assistive technologies see. `ax-tree` uses `getFullAXTree`, `ax-find` uses `queryAXTree`, and `ax-node` uses `getPartialAXTree`.

```bash
# CI check: verify all buttons have accessible names
rodney ax-find --role button --json | python3 -c "
import json, sys
buttons = json.load(sys.stdin)
unnamed = [b for b in buttons if not b.get('name', {}).get('value')]
if unnamed:
    print(f'FAIL: {len(unnamed)} button(s) missing accessible name')
    sys.exit(1)
print(f'PASS: all {len(buttons)} buttons have accessible names')
"
```

### Network interception

Rodney can intercept network requests to mock API responses or block requests entirely. Because a request has to be answered while the interception router is alive, these commands run as **persistent foreground processes** — start them in one shell, drive the browser from another, and stop with Ctrl+C.

```bash
# Serve a canned response for any request matching a URL pattern
rodney mock "*api.example.com/users*" '{"id": 1, "name": "Mock"}' --type application/json

# Custom status code and request-method filter
rodney mock "*api.example.com/login*" '{"error": "offline"}' --status 503 --method POST

# Read the response body from a file
rodney mock "*example.com/config*" -file=config.json --type application/json

# Fail matching requests client-side (e.g. to test offline behaviour)
rodney block "*.jpg" "*.gif"
rodney block "*api.example.com*" --method POST
```

The `pattern` is a glob-style URL pattern (e.g. `*api.example.com/users*`). `--method` restricts interception to a specific HTTP method; without it, all methods match. `mock` defaults to status `200` and `text/plain`; override with `--status` and `--type`.

This builds on rod's [request hijacking](https://github.com/go-rod/rod) (`Fetch` CDP domain). Use it to test error states, offline behaviour, or to stub third-party APIs in CI.

### XPath, cached resources, history, incognito

```bash
rodney click "//button[@id='submit']"   # Selectors starting with // or ( are XPath
rodney text "//div[@class='row'][2]/span"
rodney count "//a[contains(@href,'api')]"

rodney resource "/api/users"            # Cached body of a loaded resource (no new request)
rodney resource app.js script.js        # Save instead of print

rodney history                          # Navigation history, * marks current entry

rodney start --incognito                # Throwaway profile — fully deleted on rodney stop
```

### Advanced automation

```bash
rodney drag ".card" "#done-column"     # Real mouse drag (sliders, sortables, kanban)
rodney tap "#menu"                     # Touch tap (pairs with `rodney device iphone-x`)
rodney xpath-of "h1"                   # Print an element's XPath — helps building queries
rodney click "#host >>> #inner"        # >>> pierces shadow DOM boundaries

rodney onload "document.addEventListener('DOMContentLoaded', () => document.querySelector('.banner')?.remove())"
rodney onload                          # list; runs at document start on EVERY navigation (persisted)
rodney onload --clear

rodney waitpage 30                     # Wait for a new tab/popup (OAuth, window.open) and switch to it
rodney waitidle --exclude "*analytics*"  # Network idle, ignoring tracker beacons
rodney stopload                        # Stop pending loads — proceed with a half-loaded page

rodney filechooser upload.png          # Intercept file choosers (foreground, Ctrl+C to stop)
rodney monitor                         # rod's live monitor web UI (pages, console, requests)
rodney doctor                          # Self-diagnostics: chrome, ffmpeg, state, connectivity
```

### Viewport, device emulation, extra headers

```bash
rodney viewport 1280 800         # Set viewport (persists until cleared)
rodney device iphone-x           # Emulate iPhone X: viewport + DPR + touch + UA
rodney device --list             # All device presets
rodney device --clear            # Stop emulating
rodney headers Authorization="Bearer tok"   # Extra header on every request
rodney headers                   # List current headers
rodney headers --clear
```

Viewport, device, and headers persist in the session state — every subsequent rodney command re-applies them (rod would otherwise reset to its default device on each new connection).

### Handle JavaScript dialogs

A JS dialog (alert/confirm/prompt) blocks the page — and every rodney command on it. `rodney dialog` is a persistent foreground process that handles every dialog until you stop it with Ctrl+C:

```bash
rodney dialog                     # arm it, accept every dialog (default)
rodney dialog --dismiss           # reject (cancel) instead
rodney dialog --text "hello"      # answer prompt() dialogs
rodney open page-with-alert.html  # trigger — dialog gets handled, page unblocks
```

Arm it **before** triggering the dialog: an already-open dialog cannot be reached from a second connection.

### Network requests

Like `console`, but for network traffic — see every request with its status:

```bash
rodney requests                   # live stream (Ctrl+C)
rodney requests-start             # background collector -> requests.jsonl
rodney open https://example.com
rodney requests                   # buffered: "GET https://... -> 200"
rodney requests --json            # JSON lines (jq-friendly)
rodney requests-stop
```

### Console output

Rodney can read JavaScript console output (`console.log`, `console.error`, …) and browser-level log entries. Two modes:

**Live streaming** — without a background collector, `rodney console` streams events in real time (Ctrl+C to stop):

```bash
rodney console                    # stream all console output
rodney console --level error      # only errors
rodney console --json              # JSON lines (pipe to jq)
rodney console --browser           # also browser log entries (network errors, security warnings)
```

**Background collector** — captures logs *between* commands into a buffer file, so nothing is missed while you script:

```bash
rodney console-start               # start collector (captures into console.jsonl)
rodney open https://example.com
rodney click "#submit"
rodney waitstable
rodney console                     # print everything that was logged
rodney console --level error       # check for JS errors only
rodney console --clear             # print and empty the buffer
rodney console --follow            # print buffered, then tail live
rodney console-stop                # stop collector, remove buffer
```

`rodney stop` also cleans up the collector. Output format is `[level] message` per line, or JSON lines with `--json` (`{"source":"console","type":"error","args":[...]}`).

### Directory-scoped sessions

By default, Rodney stores state globally in `~/.rodney/`. You can instead create a session scoped to the current directory with `--local`:

```bash
rodney start --local          # State stored in ./.rodney/state.json
                              # Chrome data in ./.rodney/chrome-data/
rodney open https://example.com   # Auto-detects local session
rodney stop                       # Cleans up local session
```

This is useful when you want isolated browser sessions per project — each directory gets its own Chrome instance, cookies, and state.

**Auto-detection:** When neither `--local` nor `--global` is specified, Rodney checks for `./.rodney/state.json` in the current directory. If found, it uses the local session; otherwise it falls back to the global `~/.rodney/` session.

```bash
# Force global even when a local session exists
rodney --global open https://example.com

# Force local (errors if no local session)
rodney --local status
```

The `--local` and `--global` flags can appear anywhere in the command:

```bash
rodney --local start
rodney start --local          # Same effect
rodney open --global https://example.com
```

Add `.rodney/` to your `.gitignore` to keep session state out of version control.

### Save and restore logins

```bash
rodney login save klark0     # cookies + localStorage of this session → named file
rodney login load klark0     # push them back (CI box, second Mac, fresh --incognito)
rodney login list            # names, date, cookie counts, domains — never values
rodney login drop klark0     # remove the file
```

A session's profile already keeps cookies across `stop`, but that state is
bound to one machine and one profile dir. `login` makes it a **portable,
named artifact**: log in once (MFA, SSO, consent walls), reuse everywhere.
Files live in `<stateDir>/logins/<name>.json`, mode `0600` — they hold live
session tokens, so nothing ever prints them. Browser-wide via
`Storage.getCookies/setCookies`; localStorage is written per origin by a
short-lived page of that origin (storage is origin-bound).

### Shell scripting examples

```bash
# Wait for page to load and extract data
rodney start
rodney open https://example.com
rodney waitstable
title=$(rodney title)
echo "Page: $title"

# Conditional logic based on element presence
if rodney exists ".error-message"; then
    rodney text ".error-message"
fi

# Loop through pages
for url in page1 page2 page3; do
    rodney open "https://example.com/$url"
    rodney waitstable
    rodney screenshot "${url}.png"
done

rodney stop
```

## Exit codes

Rodney uses distinct exit codes to separate check failures from errors:

| Exit code | Meaning |
|---|---|
| `0` | Success |
| `1` | Check failed — the command ran successfully but the condition/assertion was not met |
| `2` | Error — something went wrong (bad arguments, no browser session, timeout, etc.) |

This makes it easy to distinguish between "the assertion is false" and "the command couldn't run" in scripts and CI pipelines.

## Using Rodney for checks

Several commands return **exit code 1** when a condition is not met, making them useful as assertions in shell scripts and CI pipelines. All of these print their result to stdout and exit cleanly — no error message is written to stderr.

### `exists` — check if an element exists in the DOM

```bash
rodney exists "h1"
# Prints "true", exits 0

rodney exists ".nonexistent"
# Prints "false", exits 1
```

### `visible` — check if an element is visible

```bash
rodney visible "#modal"
# Prints "true" and exits 0 if the element exists and is visible

rodney visible "#hidden-div"
# Prints "false" and exits 1 if the element is hidden or doesn't exist
```

### `ax-find` — check for accessibility nodes

```bash
rodney ax-find --role button --name "Submit"
# Prints the matching node(s), exits 0

rodney ax-find --role banner --name "Nonexistent"
# Prints "No matching nodes" to stderr, exits 1
```

### `assert` — assert a JavaScript expression

With one argument, checks that the expression is truthy. With two arguments, checks that the expression's value equals the expected string. Use `--message` / `-m` to set a custom failure message.

```bash
# Truthy mode — check that expression evaluates to a truthy value
rodney assert 'document.querySelector(".logged-in") !== null'
# Prints "pass", exits 0

rodney assert 'document.querySelector(".nonexistent")'
# Prints "fail: got null", exits 1

# Equality mode — check that expression result matches expected value
rodney assert 'document.title' 'Dashboard'
# Prints "pass" if title is "Dashboard", exits 0

rodney assert 'document.querySelectorAll(".item").length' '3'
# Prints "pass" if there are exactly 3 items, exits 0

rodney assert 'document.title' 'Wrong Title'
# Prints 'fail: got "Dashboard", expected "Wrong Title"', exits 1
```

The expression is evaluated the same way as `rodney js` — the result is converted to its string representation before comparison. This means `rodney assert 'document.title' 'Dashboard'` compares the unquoted string, and `rodney assert '1 + 2' '3'` compares the number as a string.

Use `--message` (or `-m`) to add a human-readable description to the failure output:

```bash
rodney assert 'document.querySelector(".logged-in")' -m "User should be logged in"
# On failure: "fail: User should be logged in (got null)"

rodney assert 'document.title' 'Dashboard' --message "Wrong page loaded"
# On failure: 'fail: Wrong page loaded (got "Home", expected "Dashboard")'
```

### Combining checks in a shell script

You can chain these together in a single script to run multiple assertions. Because check failures use exit code 1 while real errors use exit code 2, you can use `set -e` to abort on errors while handling check failures explicitly:

```bash
#!/bin/bash
set -euo pipefail

FAIL=0

check() {
    if ! "$@"; then
        echo "FAIL: $*"
        FAIL=1
    fi
}

rodney start
rodney open "https://example.com"
rodney waitstable

# Assert elements exist
check rodney exists "h1"
check rodney exists "nav"
check rodney exists "footer"

# Assert key elements are visible
check rodney visible "h1"
check rodney visible "#main-content"

# Assert JS expressions
check rodney assert 'document.title' 'Example Domain'
check rodney assert 'document.querySelectorAll("p").length' '2'
check rodney assert 'document.querySelector("h1") !== null'

# Assert accessibility requirements
check rodney ax-find --role navigation
check rodney ax-find --role heading --name "Example Domain"

rodney stop

if [ "$FAIL" -ne 0 ]; then
    echo "Some checks failed"
    exit 1
fi
echo "All checks passed"
```

This pattern is useful in CI — run Rodney as a post-deploy check, an accessibility audit, or a smoke test against a staging environment. Because exit code 2 signals an actual error (e.g. Chrome didn't start), `set -e` will abort the script immediately if something is broken rather than reporting a misleading test failure.

## Configuration

| Environment Variable | Default | Description |
|---|---|---|
| `RODNEY_HOME` | `~/.rodney` | Data directory for state and Chrome profile |
| `RODNEY_SESSION` | (none) | Named session for every command without typing `--session` — scripts and agent panes export it once. `--session` on the command line wins |
| `RODNEY_MAX_SESSIONS` | `6` | Cap on concurrent LIVE named sessions; `0` disables |
| `RODNEY_TRUE_HEADLESS` | unset | `1` = plain `--headless` on macOS (CI containers). Unset = app-mode window, started minimized (TAL-safe, no screen, no focus) |
| `ROD_CHROME_BIN` | auto | Path to Chrome/Chromium binary (falls back to `ROD_CHROME_BIN`) |
| `ROD_TIMEOUT` | `30` | Default timeout in seconds for element queries (falls back to `ROD_TIMEOUT`) |
| `HTTPS_PROXY` / `HTTP_PROXY` | (none) | Authenticated proxy auto-detected on start |

Global state is stored in `~/.rodney/state.json` with Chrome user data in `~/.rodney/chrome-data/`. When using `--local`, state is stored in `./.rodney/state.json` and `./.rodney/chrome-data/` in the current directory instead. Set `RODNEY_HOME` to override the default global directory.

## Proxy support

In environments with authenticated HTTP proxies (e.g., `HTTPS_PROXY=http://user:pass@host:port`), `rodney start` automatically:

1. Detects the proxy credentials from environment variables
2. Launches a local forwarding proxy that injects `Proxy-Authorization` headers into CONNECT requests
3. Configures Chrome to use the local proxy

This is necessary because Chrome cannot natively authenticate to proxies during HTTPS tunnel (CONNECT) establishment. The local proxy runs as a background process and is automatically cleaned up by `rodney stop`.

See [claude-code-chrome-proxy.md](claude-code-chrome-proxy.md) for detailed technical notes.

## How it works

The tool uses the [rod](https://github.com/go-rod/rod) Go library which communicates with Chrome via the DevTools Protocol (CDP) over WebSocket. Key implementation details:

- **`start`** uses rod's `launcher` package to start Chrome with `Leakless(false)` so Chrome survives after the CLI exits
- **Proxy auth** handled via a local forwarding proxy that bridges Chrome to authenticated upstream proxies
- **State persistence** via a JSON file containing the WebSocket debug URL and Chrome PID
- **Each command** creates a new rod `Browser` connection to the same Chrome instance, executes the operation, and disconnects
- **Element queries** use rod's built-in auto-wait with a configurable timeout (default 30s)
- **JS evaluation** wraps user expressions in arrow functions as required by rod's `Eval`
- **Accessibility commands** call CDP's Accessibility domain directly via rod's `proto` package (`getFullAXTree`, `queryAXTree`, `getPartialAXTree`)

## Dependencies

- [github.com/go-rod/rod](https://github.com/go-rod/rod) v0.116.2 - Chrome DevTools Protocol automation

## Commands reference

| Command | Arguments | Description |
|---|---|---|
| `start` | `[--show] [--insecure\|-k]` | Launch Chrome (headless by default, `--show` for visible) |
| `connect` | `<host:port>` | Connect to existing Chrome on remote debug port |
| `stop` | | Shut down Chrome |
| `status` | | Show browser status |
| `watch` / `unwatch` | | Show / hide (minimize) the session window |
| `sessions` | `[prune]` | List named sessions; `prune` removes dead dirs |
| `login` | `save\|load\|list\|drop <name>` | Portable login state (cookies + localStorage) |
| `open` | `<url>` | Navigate to URL |
| `back` | | Go back in history |
| `forward` | | Go forward in history |
| `reload` | `[--hard]` | Reload page (`--hard` bypasses cache) |
| `clear-cache` | | Clear the browser cache |
| `url` | | Print current URL |
| `title` | | Print page title |
| `html` | `[selector]` | Print HTML (page or element) |
| `text` | `<selector>` | Print element text content |
| `attr` | `<selector> <name>` | Print attribute value |
| `pdf` | `[file]` | Save page as PDF |
| `js` | `<expression>` | Evaluate JavaScript |
| `click` | `<selector>` | Click element |
| `input` | `<selector> <text>` | Type into input |
| `clear` | `<selector>` | Clear input |
| `file` | `<selector> <path\|->` | Set file on a file input (`-` for stdin) |
| `download` | `<selector> [file\|-]` | Download href/src target (`-` for stdout) |
| `select` | `<selector> <value>` | Select dropdown value |
| `submit` | `<selector>` | Submit form |
| `hover` | `<selector>` | Hover over element |
| `focus` | `<selector>` | Focus element |
| `wait` | `<selector>` | Wait for element to appear |
| `waitload` | | Wait for page load |
| `waitstable` | | Wait for DOM stability |
| `waitidle` | | Wait for network idle |
| `sleep` | `<seconds>` | Sleep N seconds |
| `screenshot` | `[-w N] [-h N] [file]` | Page screenshot (optional viewport size) |
| `screenshot-el` | `<selector> [file]` | Element screenshot |
| `pages` | | List tabs |
| `page` | `<index>` | Switch tab |
| `newpage` | `[url]` | Open new tab |
| `closepage` | `[index]` | Close tab |
| `exists` | `<selector>` | Check element exists (exit 1 if not) |
| `count` | `<selector>` | Count matching elements |
| `visible` | `<selector>` | Check element visible (exit 1 if not) |
| `assert` | `<expr> [expected] [-m msg]` | Assert JS expression is truthy or equals expected (exit 1 if not) |
| `ax-tree` | `[--depth N] [--json]` | Dump accessibility tree |
| `ax-find` | `[--name N] [--role R] [--json]` | Find accessible nodes |
| `ax-node` | `<selector> [--json]` | Show element accessibility info |
| `mock` | `<pattern> <response> [--status N] [--type MIME] [--method M]` | Serve canned response for matching requests (persistent) |
| `block` | `<pattern> [--method M]` | Fail matching requests client-side (persistent) |

### Gotchas

**Chromium `--single-process` → disk-filling crash loop (v0.11.0).**  The old
`--single-process` flag made Chromium unstable on complex/text-heavy pages
(SIGABRT in the pinned build) — every crash produced a ~1.2-TB VSZ core dump
via `systemd-coredump`, filling the disk in seconds. **Since 0.11.1** this flag
is removed by default; opt in with `RODNEY_SINGLE_PROCESS=1` if you need it
(gVisor/container environments). The fix also disables Chromium's
`HistoryEmbeddings` on-device AI feature which CHECK-fails on text-heavy
pages.  See commit `6d6ba90` (disk-safety) in this repo.

**Video recording fills disk on long captures.**  Video frames accumulate across
CLI invocations (capture re-attaches). **Since 0.11.1** `start-video` caps total
frame bytes at 2 GiB by default (`--max-mib 2048`; 0 = unlimited). When the cap
is hit, capture stops itself and `stop-video` reports the `CAPPED` marker.

### Global flags

| Flag | Description |
|---|---|
| `--local` | Use directory-scoped session (`./.rodney/`) |
| `--global` | Use global session (`~/.rodney/`) |
| `--version` | Print version and exit |
| `--help`, `-h`, `help` | Show help message |
