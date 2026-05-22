package agenthttp

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/TheLion/proxmoxvue-agent/internal/config"
)

const (
	defaultLogLimit = 100
	maxLogLimit     = 1000
	// tailBlockSize is the chunk read backward from end-of-file. 8 KB
	// keeps the worst case (maxLogLimit×4 lines) to a handful of reads.
	tailBlockSize = 8192
)

// handleLogs returns the tail of the rotated log file as plain text,
// oldest line first. Query params: `level` (debug|info|warn|error,
// default info) filters by minimum level; `limit` (1..1000, default
// 100) caps the line count.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	level := slog.LevelInfo
	if l := r.URL.Query().Get("level"); l != "" {
		parsed, err := config.ParseLogLevel(l)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		level = parsed
	}
	limit := defaultLogLimit
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > maxLogLimit {
			http.Error(w, "limit must be an integer in 1..1000", http.StatusBadRequest)
			return
		}
		limit = n
	}

	// Read 4x the limit so level-filtering still has enough lines left
	// to return `limit` after dropping the non-matching levels.
	raw, err := tailLines(s.logCfg.FilePath, limit*4)
	if err != nil {
		http.Error(w, "failed to read log file", http.StatusInternalServerError)
		return
	}
	out := make([]string, 0, limit)
	for _, line := range raw {
		if matchLevel(line, level) {
			out = append(out, line)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, line := range out {
		_, _ = fmt.Fprintln(w, line)
	}
}

// tailLines reads the last `limit` lines from `path`, oldest first. It
// reads tailBlockSize chunks backward from end-of-file until it has
// enough newlines or reaches the start. A missing or empty file yields
// an empty slice with no error — "no logs yet" is not a failure. A
// final line without a trailing newline is included.
func tailLines(path string, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if size == 0 {
		return []string{}, nil
	}

	var buf []byte
	offset := size
	newlines := 0
	// Accumulate blocks until we hold more than `limit` newlines (so any
	// partial leading line can be dropped) or we reach the file start.
	for offset > 0 && newlines <= limit {
		readSize := int64(tailBlockSize)
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize
		block := make([]byte, readSize)
		if _, err := f.ReadAt(block, offset); err != nil {
			return nil, err
		}
		buf = append(block, buf...)
		newlines = bytes.Count(buf, []byte{'\n'})
	}

	text := strings.TrimSuffix(string(buf), "\n")
	if text == "" {
		return []string{}, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, nil
}

// matchLevel reports whether a slog text-handler log line has a level
// at or above `min`. slog's TextHandler writes the level as a
// `level=DEBUG` attribute; the first such token on the line is the real
// level field (it precedes msg=). A line with no parseable level token
// never matches.
func matchLevel(line string, min slog.Level) bool {
	idx := strings.Index(line, "level=")
	if idx == -1 {
		return false
	}
	rest := line[idx+len("level="):]
	end := strings.IndexByte(rest, ' ')
	if end == -1 {
		end = len(rest)
	}
	lvl, err := config.ParseLogLevel(rest[:end])
	if err != nil {
		return false
	}
	return lvl >= min
}
