// niri-cast-indicator
//
// A small daemon that talks to niri's IPC socket and maintains an
// auto-reloaded window-rule include (`screencast.kdl`, next to the niri config)
// to:
//
//   - block windows from screencasts: a `blocklist` file holds app-id regexes
//     blocked by default, and `Super+Shift+click` (via `toggle`) flips the
//     focused window's block state — including un-blocking a default-blocked
//     app, which niri's own rules can't do; and
//   - while a *monitor* screencast is active, recolour the focus ring green on
//     every non-blocked window visible on a casted output, so you can see at a
//     glance what is being shared and what is hidden.
//
// The daemon owns the block list entirely (niri exposes neither block-out state
// nor its config over IPC, and a `block-out-from` rule can't be cancelled by a
// later rule). It tracks windows/workspaces/casts by id over the event stream
// and regenerates the include using each window's current app-id+title, since
// niri rules can't match by window id or output.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Green used for the "visible while casting" indicator. Matches the
// is-window-cast-target rule in config.kdl so window- and monitor-casts agree.
const (
	greenActive   = "rgb(88, 255, 37)"
	greenInactive = "rgb(61, 182, 24)"
)

type window struct {
	ID          uint64 `json:"id"`
	Title       string `json:"title"`
	AppID       string `json:"app_id"`
	WorkspaceID uint64 `json:"workspace_id"`
}

type workspace struct {
	ID     uint64 `json:"id"`
	Output string `json:"output"`
}

type daemon struct {
	niriSock    string
	ctrlSock    string
	includePath string

	mu           sync.Mutex
	regenMu      sync.Mutex
	windows      map[uint64]window
	workspaces   map[uint64]workspace
	castOutputs  map[string]bool  // outputs currently being screencast
	castWindows  map[uint64]bool  // windows that are themselves a cast target
	defaultBlock []*regexp.Regexp // app-id patterns blocked by default
	forceBlock   map[uint64]bool  // windows toggled blocked (override)
	forceVisible map[uint64]bool  // windows toggled visible (override default)
	lastContent  string
	writeInclude func(string, string) error

	regenCh chan struct{}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: niri-cast-indicator <daemon|toggle|blocked>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "daemon":
		newDaemon().run()
	case "toggle":
		toggle()
	case "blocked":
		blockedReport()
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", os.Args[1])
		os.Exit(2)
	}
}

func ctrlSockPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "niri-cast-indicator.sock")
}

// blocklistPath is the daemon's own config: app-id regexes blocked by default.
// It lives under the niri config dir so it's independent of where the binary
// is installed.
func blocklistPath() string {
	return filepath.Join(niriConfigDir(), "cast-indicator", "blocklist")
}

// niriConfigDir mirrors niri's config resolution ($NIRI_CONFIG, else
// $XDG_CONFIG_HOME/niri, else ~/.config/niri) so screencast.kdl lands next to
// the config niri actually loads.
func niriConfigDir() string {
	if p := os.Getenv("NIRI_CONFIG"); p != "" {
		return filepath.Dir(p)
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "niri")
}

func newDaemon() *daemon {
	return &daemon{
		niriSock:     os.Getenv("NIRI_SOCKET"),
		ctrlSock:     ctrlSockPath(),
		includePath:  filepath.Join(niriConfigDir(), "screencast.kdl"),
		windows:      map[uint64]window{},
		workspaces:   map[uint64]workspace{},
		castOutputs:  map[string]bool{},
		castWindows:  map[uint64]bool{},
		forceBlock:   map[uint64]bool{},
		forceVisible: map[uint64]bool{},
		writeInclude: writeAtomic,
		regenCh:      make(chan struct{}, 1),
	}
}

// ---- block-out decision ----

// loadDefaultBlock reads the blocklist file (one app-id regex per line, # for
// comments). Re-run on SIGHUP and at startup.
func (d *daemon) loadDefaultBlock() {
	var res []*regexp.Regexp
	if b, err := os.ReadFile(blocklistPath()); err == nil {
		lineNo := 0
		for ln := range strings.SplitSeq(string(b), "\n") {
			lineNo++
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, "#") {
				continue
			}
			if re, err := regexp.Compile(ln); err == nil {
				res = append(res, re)
			} else {
				_, _ = fmt.Fprintf(os.Stderr, "invalid blocklist regex %s:%d: %v\n", blocklistPath(), lineNo, err)
			}
		}
	}
	d.mu.Lock()
	d.defaultBlock = res
	d.mu.Unlock()
}

// effectiveBlocked is the source of truth for whether a window is hidden from
// screencasts: a per-window override wins, otherwise the default blocklist
// decides. Callers must hold d.mu.
func (d *daemon) effectiveBlocked(w window) bool {
	if d.forceVisible[w.ID] {
		return false
	}
	if d.forceBlock[w.ID] {
		return true
	}
	for _, re := range d.defaultBlock {
		if re.MatchString(w.AppID) {
			return true
		}
	}
	return false
}

// isGreened reports whether a window should get the green "visible while
// casting" focus ring: not blocked, not itself a cast target (handled by the
// is-window-cast-target rule in config.kdl), and on an output being cast.
func (d *daemon) isGreened(w window) bool {
	if d.effectiveBlocked(w) || d.castWindows[w.ID] {
		return false
	}
	ws, ok := d.workspaces[w.WorkspaceID]
	return ok && d.castOutputs[ws.Output]
}

// ---- client commands ----

// toggle is run by the niri keybind: it asks the daemon to flip the focused
// window's block state.
func toggle() {
	c, err := net.Dial("unix", ctrlSockPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "cast-indicator daemon not reachable:", err)
		os.Exit(1)
	}
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintln(c, "toggle")
	line, _ := bufio.NewReader(c).ReadString('\n')
	fmt.Print(line)
}

// blockedReport prints which currently-open windows the default blocklist hides
// — a quick way to check the blocklist file (per-window toggles aren't shown,
// they live only in the running daemon).
func blockedReport() {
	d := newDaemon()
	d.loadDefaultBlock()
	fmt.Printf("%d default-block pattern(s)\n", len(d.defaultBlock))
	raw := d.query(`"Windows"`)
	var w struct {
		Windows []window `json:"Windows"`
	}
	if json.Unmarshal(raw, &w) != nil {
		fmt.Fprintln(os.Stderr, "could not query niri windows")
		os.Exit(1)
		return
	}
	for _, win := range w.Windows {
		if d.effectiveBlocked(win) {
			fmt.Printf("  blocked: app-id=%q title=%q\n", win.AppID, win.Title)
		}
	}
}

// ---- daemon ----

func (d *daemon) run() {
	if d.niriSock == "" {
		fmt.Fprintln(os.Stderr, "NIRI_SOCKET is not set; are we running under niri?")
		os.Exit(1)
	}

	// Seed lastContent with whatever is on disk so an unchanged state on
	// startup doesn't trigger a spurious niri reload.
	if b, err := os.ReadFile(d.includePath); err == nil {
		d.lastContent = string(b)
	}

	d.loadDefaultBlock()
	go d.debouncer()
	go d.eventLoop()
	go d.watchSignals()

	d.refreshCasts()
	d.requestRegen()

	if err := os.RemoveAll(d.ctrlSock); err != nil {
		fmt.Fprintln(os.Stderr, "removing stale control socket:", err)
	}
	ln, err := net.Listen("unix", d.ctrlSock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "listen on control socket:", err)
		os.Exit(1)
	}
	defer func() { _ = ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			continue
		}
		d.handleControl(conn)
	}
}

func (d *daemon) handleControl(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	switch strings.TrimSpace(line) {
	case "toggle":
		w, ok := d.focusedWindow()
		if !ok {
			_, _ = fmt.Fprintln(conn, "no focused window")
			return
		}
		d.mu.Lock()
		d.windows[w.ID] = w // make sure we know its app-id/title
		if d.effectiveBlocked(w) {
			d.forceVisible[w.ID] = true
			delete(d.forceBlock, w.ID)
			_, _ = fmt.Fprintf(conn, "screencast: SHOWING %q\n", w.Title)
		} else {
			d.forceBlock[w.ID] = true
			delete(d.forceVisible, w.ID)
			_, _ = fmt.Fprintf(conn, "screencast: BLOCKED %q\n", w.Title)
		}
		d.mu.Unlock()
		d.requestRegen()
	default:
		_, _ = fmt.Fprintln(conn, "unknown command")
	}
}

// ---- niri IPC ----

// query sends a single request and returns the inner value of the {"Ok": ...}
// reply (nil on any error).
func (d *daemon) query(req string) json.RawMessage {
	c, err := net.Dial("unix", d.niriSock)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintf(c, "%s\n", req)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil
	}
	var resp struct {
		Ok json.RawMessage `json:"Ok"`
	}
	if json.Unmarshal(line, &resp) != nil {
		return nil
	}
	return resp.Ok
}

func (d *daemon) focusedWindow() (window, bool) {
	raw := d.query(`"FocusedWindow"`)
	var w struct {
		FocusedWindow *window `json:"FocusedWindow"`
	}
	if json.Unmarshal(raw, &w) != nil || w.FocusedWindow == nil {
		return window{}, false
	}
	return *w.FocusedWindow, true
}

func (d *daemon) refreshCasts() {
	raw := d.query(`"Casts"`)
	var wrap struct {
		Casts []json.RawMessage `json:"Casts"`
	}
	if json.Unmarshal(raw, &wrap) != nil {
		return
	}
	outs := map[string]bool{}
	wins := map[uint64]bool{}
	for _, c := range wrap.Casts {
		var cc struct {
			Target map[string]json.RawMessage `json:"target"`
		}
		if json.Unmarshal(c, &cc) != nil {
			continue
		}
		// target is an externally tagged enum: {"Output":{...}} | {"Window":{...}}.
		// Field names inside aren't load-bearing here — pull the string (output
		// name) or number (window id) out generically so we're robust to them.
		for variant, inner := range cc.Target {
			switch variant {
			case "Output":
				if s, ok := firstString(inner); ok {
					outs[s] = true
				}
			case "Window":
				if n, ok := firstNumber(inner); ok {
					wins[n] = true
				}
			}
		}
	}
	d.mu.Lock()
	d.castOutputs = outs
	d.castWindows = wins
	d.mu.Unlock()
}

func firstString(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		for _, v := range m {
			if s, ok := v.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

func firstNumber(raw json.RawMessage) (uint64, bool) {
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return uint64(f), true
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		for _, v := range m {
			if f, ok := v.(float64); ok {
				return uint64(f), true
			}
		}
	}
	return 0, false
}

// watchSignals reloads the blocklist on SIGHUP (`pkill -HUP niri-cast-indic`).
func (d *daemon) watchSignals() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	for range ch {
		d.loadDefaultBlock()
		d.requestRegen()
	}
}

func (d *daemon) eventLoop() {
	for {
		d.streamEvents()
		time.Sleep(time.Second) // reconnect backoff
	}
}

func (d *daemon) streamEvents() {
	c, err := net.Dial("unix", d.niriSock)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintf(c, "\"EventStream\"\n")
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		d.handleEvent(line)
	}
}

func (d *daemon) handleEvent(line []byte) {
	var ev map[string]json.RawMessage
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	for name, payload := range ev {
		switch name {
		case "WindowsChanged":
			var p struct {
				Windows []window `json:"windows"`
			}
			if json.Unmarshal(payload, &p) != nil {
				continue
			}
			d.mu.Lock()
			d.windows = map[uint64]window{}
			for _, w := range p.Windows {
				d.windows[w.ID] = w
			}
			d.mu.Unlock()
			d.requestRegen()
		case "WindowOpenedOrChanged":
			var p struct {
				Window window `json:"window"`
			}
			if json.Unmarshal(payload, &p) != nil {
				continue
			}
			d.mu.Lock()
			d.windows[p.Window.ID] = p.Window
			d.mu.Unlock()
			d.requestRegen()
		case "WindowClosed":
			var p struct {
				ID uint64 `json:"id"`
			}
			if json.Unmarshal(payload, &p) != nil {
				continue
			}
			d.mu.Lock()
			delete(d.windows, p.ID)
			delete(d.forceBlock, p.ID)
			delete(d.forceVisible, p.ID)
			d.mu.Unlock()
			d.requestRegen()
		case "WorkspacesChanged":
			var p struct {
				Workspaces []workspace `json:"workspaces"`
			}
			if json.Unmarshal(payload, &p) != nil {
				continue
			}
			d.mu.Lock()
			d.workspaces = map[uint64]workspace{}
			for _, w := range p.Workspaces {
				d.workspaces[w.ID] = w
			}
			d.mu.Unlock()
			d.requestRegen()
		case "CastsChanged", "CastStartedOrChanged", "CastStopped":
			d.refreshCasts()
			d.requestRegen()
		}
	}
}

// ---- include generation ----

func (d *daemon) requestRegen() {
	select {
	case d.regenCh <- struct{}{}:
	default:
	}
}

func (d *daemon) debouncer() {
	var timer *time.Timer
	for range d.regenCh {
		if timer != nil {
			timer.Stop()
		}
		timer = time.AfterFunc(150*time.Millisecond, d.regen)
	}
}

func (d *daemon) regen() {
	d.regenMu.Lock()
	defer d.regenMu.Unlock()

	d.mu.Lock()
	content := d.render()
	changed := content != d.lastContent
	d.mu.Unlock()
	if !changed {
		return
	}
	writeInclude := d.writeInclude
	if writeInclude == nil {
		writeInclude = writeAtomic
	}
	if err := writeInclude(d.includePath, content); err != nil {
		fmt.Fprintln(os.Stderr, "writing include:", err)
		return
	}
	d.mu.Lock()
	d.lastContent = content
	d.mu.Unlock()
}

func (d *daemon) render() string {
	var b strings.Builder
	b.WriteString("// Generated by niri-cast-indicator. Do not edit — overwritten at runtime.\n\n")

	// Block-out for every effectively-blocked window. Deduped by matcher so a
	// fully-blocked app collapses to one app-id rule (which also covers windows
	// of that app opened later).
	seen := map[string]bool{}
	for _, w := range d.sortedWindows() {
		if !d.effectiveBlocked(w) {
			continue
		}
		m := d.matcher(w, d.effectiveBlocked)
		if seen[m] {
			continue
		}
		seen[m] = true
		b.WriteString("window-rule {\n")
		fmt.Fprintf(&b, "    %s\n", m)
		b.WriteString("    block-out-from \"screencast\"\n")
		b.WriteString("}\n\n")
	}

	// Green focus ring on non-blocked windows visible on a casted output.
	// Recolouring the ring (not adding a border) keeps window geometry, so
	// nothing shifts when a cast starts or stops.
	seen = map[string]bool{}
	for _, w := range d.sortedWindows() {
		if !d.isGreened(w) {
			continue
		}
		m := d.matcher(w, d.isGreened)
		if seen[m] {
			continue
		}
		seen[m] = true
		b.WriteString("window-rule {\n")
		fmt.Fprintf(&b, "    %s\n", m)
		b.WriteString("    focus-ring {\n")
		fmt.Fprintf(&b, "        active-gradient from=%q to=%q angle=180 relative-to=\"workspace-view\"\n", greenActive, greenInactive)
		b.WriteString("    }\n")
		b.WriteString("}\n\n")
	}

	return b.String()
}

func (d *daemon) sortedWindows() []window {
	ws := make([]window, 0, len(d.windows))
	for _, w := range d.windows {
		ws = append(ws, w)
	}
	sort.Slice(ws, func(i, j int) bool { return ws[i].ID < ws[j].ID })
	return ws
}

// matcher builds the narrowest stable matcher for a window. niri can't match by
// id, so we prefer app-id alone (stable across title changes, and covers future
// windows of the app) and only fall back to app-id+title when another window of
// the same app needs different treatment — otherwise an app with an animated
// title would thrash the config.
func (d *daemon) matcher(w window, same func(window) bool) string {
	ambiguous := w.AppID == ""
	if !ambiguous {
		for _, o := range d.windows {
			if o.ID == w.ID || o.AppID != w.AppID {
				continue
			}
			if !same(o) {
				ambiguous = true
				break
			}
		}
	}
	if ambiguous {
		return fmt.Sprintf("match app-id=%s title=%s", reLiteral(w.AppID), reLiteral(w.Title))
	}
	return "match app-id=" + reLiteral(w.AppID)
}

func reLiteral(s string) string {
	// QuoteMeta neutralises regex metacharacters; the raw KDL string keeps niri
	// from re-interpreting backslashes. Pick a delimiter that cannot be closed by
	// the window title/app-id itself.
	pattern := `^` + regexp.QuoteMeta(s) + `$`
	hashes := "#"
	for strings.Contains(pattern, `"`+hashes) {
		hashes += "#"
	}
	return `r` + hashes + `"` + pattern + `"` + hashes
}

func writeAtomic(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".screencast-*.kdl")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("rename temp: %w", err)
	}
	return nil
}
