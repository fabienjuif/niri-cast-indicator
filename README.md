# niri-cast-indicator

A small Go daemon for [niri](https://github.com/YaLTeR/niri) that does two things
around screencasting:

1. **Per-window screencast block-out you can toggle.** Apps in a `blocklist` are
   hidden from screencasts by default, and `Super+Shift+click` flips the focused
   window's block state at runtime — *including un-blocking a default-blocked
   app*, which niri's own window rules can't do.
2. **A "what's being shared" indicator.** While a monitor is being screencast,
   every non-blocked window visible on that output gets a **green focus ring**;
   blocked windows keep the normal (violet) ring and are blacked out in the
   cast. At a glance you can tell what the audience sees.

It does this by tracking windows/workspaces/casts over niri's IPC socket and
regenerating an auto-reloaded window-rule include (`screencast.kdl`, placed next
to your niri config).

## Why a daemon?

niri can't express this with static config alone:

- **No native block-out toggle.** niri has no action to toggle `block-out-from`
  per window, and `block-out-from` only accepts `screencast`/`screen-capture` —
  there's no "off" value and a later rule can't cancel an earlier one. So the
  *only* way to make blocking toggleable both ways is to own the block list
  externally and emit block-out rules only for what's currently blocked.
- **Rules can't match by window id or output.** niri matches windows by
  app-id/title only. The daemon tracks the precise window *ids* it cares about
  and renders matchers from each window's *current* app-id+title, keeping the
  coarse matchers in sync as titles change. When every window of an app gets the
  same treatment it collapses to a single stable `app-id` matcher (so an
  animated title doesn't thrash the config, and future windows of that app are
  covered immediately).
- **niri doesn't expose block-out state or its config over IPC.** Hence the
  daemon owns the default block list itself rather than reading niri's config.

## Build & install

Requires Go (built with 1.26) and niri (built against 26.04). Stdlib only, no
dependencies.

```sh
make            # build the binary (default target)
make install    # build, install to ~/.local/bin, drop a default blocklist
```

`make install` installs the binary to `~/.local/bin/niri-cast-indicator` and, if
you don't already have one, a default blocklist to
`~/.config/niri/cast-indicator/blocklist`. Override the prefix with
`make install PREFIX=/usr/local`.

## Wire it into niri

In your `config.kdl` (assumes `~/.local/bin` is on niri's `PATH`, like its other
bare-command spawns):

```kdl
// Start the daemon
spawn-at-startup "niri-cast-indicator" "daemon"

// Toggle the focused window's screencast block-out
binds {
    Mod+Shift+MouseLeft { spawn "niri-cast-indicator" "toggle"; }
}

// Pull in the rules the daemon generates (resolved relative to config.kdl)
include "screencast.kdl"
```

The green indicator recolours the focus ring, so your `layout { focus-ring { … } }`
should be on (the default). A single-window share is already handled by niri's
`is-window-cast-target=true` matcher if you have a rule for it; the daemon covers
the monitor-share case.

## Configure the default block list

`~/.config/niri/cast-indicator/blocklist` holds one **app-id regex** per line;
`#` starts a comment:

```
^com\.slack\.Slack$
^com\.discordapp\.Discord$
^org\.signal\.Signal$
```

Find an app-id with `niri msg windows`. Reload after editing without restarting:

```sh
pkill -HUP niri-cast-indic     # note: process name is truncated to 15 chars
```

## Usage

| Command                          | What it does                                                   |
| -------------------------------- | ------------------------------------------------------------- |
| `niri-cast-indicator daemon`     | Run the daemon (normally via `spawn-at-startup`).             |
| `niri-cast-indicator toggle`     | Toggle the **focused** window's block state (bound to a key). |
| `niri-cast-indicator blocked`    | Print which open windows the default blocklist hides.         |

`toggle` acts on the focused window. With `focus-follows-mouse` enabled,
`Super+Shift+click` targets the window you click — make sure it's focused (hover
it) first.

## Development

```sh
make setup   # install golangci-lint into $(go env GOPATH)/bin
make ci      # build + go vet + go test + golangci-lint (what CI runs)
make lint    # golangci-lint only
make clean
```

CI (`.github/workflows/ci.yml`) installs golangci-lint and runs `make ci`, so the
checks are identical locally and in CI. Lint config is in `.golangci.yml`.

Commits follow the [gitmoji](https://gitmoji.dev) convention, using the
`:shortcode:` (full-text) form: a leading emoji code and a single-line summary
under 80 chars, e.g. `:sparkles: add per-window screencast toggle`.

## Notes & limitations

- **Per-window toggles are in-memory.** They reset if the daemon or niri
  restarts; windows then fall back to the `blocklist` defaults. (Block-out is a
  transient "make this private now" action.)
- **app-id+title matching isn't a window id.** Two windows with the same app-id
  *and* title would be treated together. The daemon re-renders on title changes
  to stay accurate.
- **`niri -c <path>` isn't detected.** Config-dir discovery follows
  `$NIRI_CONFIG` → `$XDG_CONFIG_HOME/niri` → `~/.config/niri`; a `-c` override on
  niri's command line can't be observed over IPC.
- The daemon writes `screencast.kdl` atomically; niri auto-reloads it. Our own
  writes are idempotent, so they don't loop.

## License

MIT — see [LICENSE](LICENSE).
