package agenthttp

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
)

// writeLogFile writes content to a temp file and returns its path.
func writeLogFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// numberedLines builds n lines "line 1".."line n", newline-terminated.
func numberedLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

// countLines counts the non-empty lines in a plain-text body.
func countLines(s string) int {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func TestTailLines_MissingFile(t *testing.T) {
	got, err := tailLines(filepath.Join(t.TempDir(), "nope.log"), 10)
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("want empty slice, got %v", got)
	}
}

func TestTailLines_EmptyFile(t *testing.T) {
	got, err := tailLines(writeLogFile(t, ""), 10)
	if err != nil || len(got) != 0 {
		t.Errorf("empty file should yield []; got %v err %v", got, err)
	}
}

func TestTailLines_FewerLinesThanLimit(t *testing.T) {
	got, err := tailLines(writeLogFile(t, numberedLines(5)), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0] != "line 1" || got[4] != "line 5" {
		t.Errorf("want 5 lines line1..line5, got %v", got)
	}
}

func TestTailLines_MoreLinesThanLimit(t *testing.T) {
	got, err := tailLines(writeLogFile(t, numberedLines(100)), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 || got[0] != "line 91" || got[9] != "line 100" {
		t.Errorf("want last 10 lines line91..line100, got %v", got)
	}
}

func TestTailLines_NoTrailingNewline(t *testing.T) {
	got, err := tailLines(writeLogFile(t, "a\nb\nc"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[2] != "c" {
		t.Errorf("last line without trailing newline must be kept, got %v", got)
	}
}

// TestTailLines_AcrossBlockBoundary uses ~200-byte lines so the tail
// spans several 8 KB read blocks — guards the backward-read loop.
func TestTailLines_AcrossBlockBoundary(t *testing.T) {
	var b strings.Builder
	pad := strings.Repeat("x", 190)
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line %d %s\n", i, pad)
	}
	got, err := tailLines(writeLogFile(t, b.String()), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 {
		t.Fatalf("want 10 lines, got %d", len(got))
	}
	if !strings.HasPrefix(got[0], "line 91 ") || !strings.HasPrefix(got[9], "line 100 ") {
		t.Errorf("block-boundary tail wrong: first=%q last=%q", got[0], got[9])
	}
}

func TestMatchLevel(t *testing.T) {
	cases := []struct {
		name string
		line string
		min  slog.Level
		want bool
	}{
		{"debug line vs info min", `time=t level=DEBUG msg=x`, slog.LevelInfo, false},
		{"info line vs debug min", `time=t level=INFO msg=x`, slog.LevelDebug, true},
		{"error line vs warn min", `time=t level=ERROR msg=x`, slog.LevelWarn, true},
		{"info line vs info min", `time=t level=INFO msg=x`, slog.LevelInfo, true},
		{"no level token", `just some text`, slog.LevelInfo, false},
		{"empty line", ``, slog.LevelInfo, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchLevel(tc.line, tc.min); got != tc.want {
				t.Errorf("matchLevel(%q, %v)=%v want %v", tc.line, tc.min, got, tc.want)
			}
		})
	}
}

// mixedLevelLog builds n lines cycling DEBUG/INFO/ERROR.
func mixedLevelLog(n int) string {
	levels := []string{"DEBUG", "INFO", "ERROR"}
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "time=2026-05-22T10:00:%02dZ level=%s msg=event n=%d\n", i%60, levels[i%3], i)
	}
	return b.String()
}

func TestHandleLogs_FilterByLevel(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), writeLogFile(t, mixedLevelLog(30)))

	rec := callAuthed(s, s.handleLogs, "/logs?level=debug&limit=100")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", rec.Code)
	}
	if n := countLines(rec.Body.String()); n != 30 {
		t.Errorf("level=debug → %d lines, want 30", n)
	}

	rec = callAuthed(s, s.handleLogs, "/logs?level=warn&limit=100")
	if n := countLines(rec.Body.String()); n != 10 {
		t.Errorf("level=warn → %d lines, want 10 (ERROR only)", n)
	}
}

func TestHandleLogs_LimitParam(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), writeLogFile(t, mixedLevelLog(60)))

	rec := callAuthed(s, s.handleLogs, "/logs?level=debug&limit=5")
	if n := countLines(rec.Body.String()); n != 5 {
		t.Errorf("limit=5 → %d lines, want 5", n)
	}

	for _, bad := range []string{"/logs?limit=0", "/logs?limit=99999", "/logs?limit=abc", "/logs?level=bogus"} {
		rec := callAuthed(s, s.handleLogs, bad)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s → status %d, want 400", bad, rec.Code)
		}
	}
}

func TestHandleLogs_MissingFileIsEmpty(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), filepath.Join(t.TempDir(), "nope.log"))
	rec := callAuthed(s, s.handleLogs, "/logs")
	if rec.Code != http.StatusOK {
		t.Errorf("missing log file should be 200 empty, got %d", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != "" {
		t.Errorf("want empty body, got %q", rec.Body.String())
	}
}

// TestHandleLogs_ChronologicalOrder verifies oldest-first ordering.
func TestHandleLogs_ChronologicalOrder(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), writeLogFile(t, mixedLevelLog(30)))
	rec := callAuthed(s, s.handleLogs, "/logs?level=debug&limit=100")
	lines := strings.Split(strings.TrimRight(rec.Body.String(), "\n"), "\n")
	if len(lines) != 30 {
		t.Fatalf("want 30 lines, got %d", len(lines))
	}
	if !strings.Contains(lines[0], "n=0") || !strings.Contains(lines[29], "n=29") {
		t.Errorf("not chronological: first=%q last=%q", lines[0], lines[29])
	}
}
