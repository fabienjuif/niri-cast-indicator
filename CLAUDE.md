# CLAUDE.md

Guidance for Claude Code working in this repo. See `README.md` for user-facing
docs; this file is about *how the code works and how to change it safely*.

## What this is

A single-binary Go daemon (`main.go`, stdlib only) that drives niri screencast
block-out and a "visible while casting" indicator by regenerating an
auto-reloaded niri include. One file, no deps, no tests yet.

## Hard constraints (verified against niri 26.04 — don't relitigate)

These shaped the whole design; changing them needs re-verification against niri,
not assumptions:

- **niri exposes no per-window block-out state and no config over IPC.** The
  `Window` object has 10 fields, none about block-out; `Config`/`WindowRules`
  requests are rejected. So the daemon *owns* the block list; it does not read
  niri's config.
- **`block-out-from` can't be turned off.** It accepts only `screencast` /
  `screen-capture`, and a later window-rule can't cancel an earlier one. The
  only way to un-block is to *not emit* the rule — hence daemon-owned blocking.
- **niri window rules can't match by window id or output** — only app-id/title
  (regex). Everything precise (per-window toggles, per-output greening) is
  computed in the daemon, then rendered as app-id/title matchers.
- **niri has no "window under pointer" / pointer-position IPC.** `toggle` acts on
  the focused window by design.

## Architecture

- **State** (under `d.mu`): `windows`, `workspaces`, `castOutputs`/`castWindows`,
  `defaultBlock` (regexes from `blocklist`), and per-window overrides
  `forceBlock` / `forceVisible`.
- **`effectiveBlocked(w)`** is the single source of truth: `forceVisible` →
  `forceBlock` → `defaultBlock`. Both block-out and green decisions derive from
  it. Touch this carefully.
- **Event-driven, no polling.** `streamEvents` reads niri's `EventStream`;
  window/workspace/cast events update state and call `requestRegen()`. Cast
  events re-query `Casts` (authoritative) rather than parsing event payloads.
- **`render()`** emits block-out rules for every `effectiveBlocked` window and
  green focus-ring rules for every `isGreened` window, **deduped by matcher
  string**. `regen()` is debounced (150ms) and writes only when content changed
  (atomic temp+rename); niri auto-reloads. Idempotent writes → no reload loop.
- **`matcher()`** is the key subtlety: returns `app-id`-only when every same-app
  window shares the treatment (stable, covers future windows), else
  `app-id+title`. This is what stops animated titles from thrashing the config.
- **Control socket** (`$XDG_RUNTIME_DIR/niri-cast-indicator.sock`): the `toggle`
  client connects and the daemon flips the focused window via `effectiveBlocked`.
- **SIGHUP** reloads `blocklist`.

## niri IPC quick reference

Connect to `$NIRI_SOCKET`, send one JSON request line, read one `{"Ok":…}` line.
Used: `"FocusedWindow"`, `"Casts"`, `"Windows"`, and `"EventStream"` (then a
stream of event objects). Cast target is an externally-tagged enum
(`{"Output":…}` / `{"Window":…}`); parsing is intentionally field-name-agnostic
(`firstString`/`firstNumber`) since the inner shape wasn't pinned down.

## Working on it

- Build: `make` (default target). `make ci` runs the full gate (build + `go vet`
  + `go test` + `golangci-lint`) — same as CI, which just calls `make ci`. Lint
  config is `.golangci.yml` (strict: `default: all` minus linters that don't fit
  a CLI/IPC daemon — see the reasons inline). Keep it at 0 issues.
- `make install` puts the binary in `~/.local/bin`; niri spawns it by bare name.
  The `blocklist` lives at `~/.config/niri/cast-indicator/blocklist` (via
  `niriConfigDir()`), independent of the binary location — don't tie it back to
  `os.Executable()`.
- After rebuilding, restart the daemon.
- **Restarting the daemon:** the process `comm` is truncated to 15 chars
  (`niri-cast-indic`). Use `ps -o pid= -C niri-cast-indic` to find it; **do not**
  `pkill -f niri-cast-indicator` — it matches (and kills) your own shell command.
  Start detached: `setsid ./niri-cast-indicator daemon >/tmp/log 2>&1 </dev/null &`.
- Validate generated KDL with `niri validate` before relying on a reload.
- Manual checks: `./niri-cast-indicator blocked` (default list vs live windows);
  `cat ~/.config/niri/screencast.kdl` after toggling / starting a monitor cast.
  Focus a specific window for testing with `niri msg action focus-window --id N`.
- The green indicator must stay a **focus-ring recolour, not a border** — a
  border takes layout space and shifts windows when casts start/stop.

## Conventions

- Keep it stdlib-only and single-file unless there's a strong reason.
- **Commits follow [gitmoji](https://gitmoji.dev):** a leading emoji in
  `:shortcode:` (full-text) form, then a single-line, lower-case summary. No
  `Co-Authored-By` trailer. Format: `:shortcode: <summary>` — e.g.
  `:sparkles: add per-window screencast toggle`. Keep the whole subject
  (shortcode included) under 80 chars. Common ones here:
  `:sparkles:` feature · `:bug:` fix · `:recycle:` refactor · `:memo:` docs ·
  `:wrench:` config/tooling · `:construction_worker:` CI · `:white_check_mark:`
  tests · `:fire:` remove code · `:zap:` perf.
