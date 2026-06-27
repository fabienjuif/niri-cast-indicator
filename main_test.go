package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const previousContent = "previous content"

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
		lastContent:  previousContent,
	}

	d.regen()

	if d.lastContent != previousContent {
		t.Fatalf("lastContent changed after failed write: %q", d.lastContent)
	}
}

func TestRegenSerializesOverlappingWrites(t *testing.T) {
	t.Parallel()

	firstWriteStarted := make(chan struct{})
	releaseFirstWrite := make(chan struct{})
	done := make(chan struct{})
	var (
		writeMu   sync.Mutex
		active    int
		maxActive int
		writes    []string
	)

	d := &daemon{
		includePath:  filepath.Join(t.TempDir(), "screencast.kdl"),
		windows:      map[uint64]window{1: {ID: 1, AppID: "old.app"}},
		workspaces:   map[uint64]workspace{},
		castOutputs:  map[string]bool{},
		castWindows:  map[uint64]bool{},
		defaultBlock: []*regexp.Regexp{regexp.MustCompile(`.`)},
		forceBlock:   map[uint64]bool{},
		forceVisible: map[uint64]bool{},
		lastContent:  previousContent,
		writeInclude: func(_ string, content string) error {
			writeMu.Lock()
			active++
			if active > maxActive {
				maxActive = active
			}
			writes = append(writes, content)
			call := len(writes)
			writeMu.Unlock()

			if call == 1 {
				close(firstWriteStarted)
				<-releaseFirstWrite
			}

			writeMu.Lock()
			active--
			writeMu.Unlock()
			return nil
		},
	}

	go func() {
		defer close(done)
		d.regen()
	}()

	<-firstWriteStarted
	d.mu.Lock()
	d.windows[1] = window{ID: 1, AppID: "new.app"}
	d.mu.Unlock()
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		d.regen()
	}()

	close(releaseFirstWrite)
	<-done
	<-secondDone

	writeMu.Lock()
	defer writeMu.Unlock()
	if maxActive != 1 {
		t.Fatalf("regen wrote concurrently, max active writes = %d", maxActive)
	}
	if len(writes) != 2 {
		t.Fatalf("write count = %d, want 2", len(writes))
	}
	if !strings.Contains(d.lastContent, "new\\.app") {
		t.Fatalf("lastContent did not reflect latest render: %q", d.lastContent)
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
