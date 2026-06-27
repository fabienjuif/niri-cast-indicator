package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReLiteralChoosesSafeRawStringDelimiter(t *testing.T) {
	t.Parallel()

	got := reLiteral(`title with "#### inside`)
	if !strings.HasPrefix(got, `r#####"`) || !strings.HasSuffix(got, `"#####`) {
		t.Fatalf("reLiteral used unsafe delimiter: %q", got)
	}
	if strings.Contains(strings.TrimSuffix(strings.TrimPrefix(got, `r#####"`), `"#####`), `"#####`) {
		t.Fatalf("raw string body still contains its terminator: %q", got)
	}
}

func TestRegenRetriesAfterWriteFailure(t *testing.T) {
	t.Parallel()

	d := &daemon{
		includePath:  filepath.Join(t.TempDir(), "missing", "screencast.kdl"),
		windows:      map[uint64]window{},
		workspaces:   map[uint64]workspace{},
		castOutputs:  map[string]bool{},
		castWindows:  map[uint64]bool{},
		forceBlock:   map[uint64]bool{},
		forceVisible: map[uint64]bool{},
		lastContent:  "previous content",
	}

	d.regen()

	if d.lastContent != "previous content" {
		t.Fatalf("lastContent changed after failed write: %q", d.lastContent)
	}
}

func TestLoadDefaultBlockReportsInvalidRegex(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("NIRI_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", configHome)

	blocklistDir := filepath.Join(configHome, "niri", "cast-indicator")
	if err := os.MkdirAll(blocklistDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocklistDir, "blocklist"), []byte("^\n[\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stderr := captureStderr(t, func() {
		d := newDaemon()
		d.loadDefaultBlock()
		if len(d.defaultBlock) != 1 {
			t.Fatalf("defaultBlock length = %d, want 1", len(d.defaultBlock))
		}
	})

	if !strings.Contains(stderr, "invalid blocklist regex") || !strings.Contains(stderr, "blocklist:2") {
		t.Fatalf("stderr did not report invalid regex with line number: %q", stderr)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()

	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = old
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := io.Copy(&b, r); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
