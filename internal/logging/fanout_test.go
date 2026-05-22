package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// newFanoutPair builds a FanoutHandler over two text handlers backed by
// bytes.Buffers, one per requested level. Returns the logger plus both
// buffers so a test can assert which output saw a record.
func newFanoutPair(stderrLevel, fileLevel slog.Level) (*slog.Logger, *bytes.Buffer, *bytes.Buffer) {
	var stderrBuf, fileBuf bytes.Buffer
	stderrH := slog.NewTextHandler(&stderrBuf, &slog.HandlerOptions{Level: stderrLevel})
	fileH := slog.NewTextHandler(&fileBuf, &slog.HandlerOptions{Level: fileLevel})
	return slog.New(NewFanout(stderrH, fileH)), &stderrBuf, &fileBuf
}

func TestFanout_Routing(t *testing.T) {
	cases := []struct {
		name        string
		stderrLevel slog.Level
		fileLevel   slog.Level
		logFn       func(l *slog.Logger)
		wantStderr  bool
		wantFile    bool
	}{
		{
			name: "DEBUG goes to file only", stderrLevel: slog.LevelInfo, fileLevel: slog.LevelDebug,
			logFn: func(l *slog.Logger) { l.Debug("msg") }, wantStderr: false, wantFile: true,
		},
		{
			name: "INFO goes to both", stderrLevel: slog.LevelInfo, fileLevel: slog.LevelDebug,
			logFn: func(l *slog.Logger) { l.Info("msg") }, wantStderr: true, wantFile: true,
		},
		{
			name: "WARN goes to both", stderrLevel: slog.LevelInfo, fileLevel: slog.LevelDebug,
			logFn: func(l *slog.Logger) { l.Warn("msg") }, wantStderr: true, wantFile: true,
		},
		{
			name: "DEBUG goes nowhere when no child wants it", stderrLevel: slog.LevelInfo, fileLevel: slog.LevelInfo,
			logFn: func(l *slog.Logger) { l.Debug("msg") }, wantStderr: false, wantFile: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, stderrBuf, fileBuf := newFanoutPair(tc.stderrLevel, tc.fileLevel)
			tc.logFn(logger)
			if got := stderrBuf.Len() > 0; got != tc.wantStderr {
				t.Errorf("stderr received=%v want %v (buf=%q)", got, tc.wantStderr, stderrBuf.String())
			}
			if got := fileBuf.Len() > 0; got != tc.wantFile {
				t.Errorf("file received=%v want %v (buf=%q)", got, tc.wantFile, fileBuf.String())
			}
		})
	}
}

// TestFanout_WithAttrsPropagates verifies WithAttrs reaches every child:
// an attr set on the logger must appear in both outputs.
func TestFanout_WithAttrsPropagates(t *testing.T) {
	logger, stderrBuf, fileBuf := newFanoutPair(slog.LevelInfo, slog.LevelDebug)
	logger.With(slog.String("k", "v")).Info("msg")
	if !strings.Contains(stderrBuf.String(), "k=v") {
		t.Errorf("stderr missing attr: %q", stderrBuf.String())
	}
	if !strings.Contains(fileBuf.String(), "k=v") {
		t.Errorf("file missing attr: %q", fileBuf.String())
	}
}

// TestFanout_WithGroupPropagates verifies WithGroup reaches every child.
func TestFanout_WithGroupPropagates(t *testing.T) {
	logger, stderrBuf, fileBuf := newFanoutPair(slog.LevelInfo, slog.LevelDebug)
	logger.WithGroup("grp").Info("msg", slog.String("k", "v"))
	if !strings.Contains(stderrBuf.String(), "grp.k=v") {
		t.Errorf("stderr missing grouped attr: %q", stderrBuf.String())
	}
	if !strings.Contains(fileBuf.String(), "grp.k=v") {
		t.Errorf("file missing grouped attr: %q", fileBuf.String())
	}
}

// mutatingHandler is a child that calls AddAttrs on the record it
// receives. If FanoutHandler.Handle did not Clone the record, this
// mutation would leak into the attr backing array seen by sibling
// handlers processed afterwards.
type mutatingHandler struct{ next slog.Handler }

func (m mutatingHandler) Enabled(ctx context.Context, l slog.Level) bool { return true }
func (m mutatingHandler) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(slog.String("injected", "leak"))
	return m.next.Handle(ctx, r)
}
func (m mutatingHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return mutatingHandler{next: m.next.WithAttrs(a)}
}
func (m mutatingHandler) WithGroup(n string) slog.Handler {
	return mutatingHandler{next: m.next.WithGroup(n)}
}

// TestFanout_RecordClonedPerChild proves each child gets an independent
// copy: a mutating first child must not contaminate the second.
func TestFanout_RecordClonedPerChild(t *testing.T) {
	var mutBuf, cleanBuf bytes.Buffer
	mut := mutatingHandler{next: slog.NewTextHandler(&mutBuf, nil)}
	clean := slog.NewTextHandler(&cleanBuf, nil)
	logger := slog.New(NewFanout(mut, clean))

	logger.Info("msg", slog.String("real", "value"))

	if !strings.Contains(mutBuf.String(), "injected=leak") {
		t.Errorf("mutating child should see its own injected attr: %q", mutBuf.String())
	}
	if strings.Contains(cleanBuf.String(), "injected") {
		t.Errorf("clean child must not see the sibling's mutation: %q", cleanBuf.String())
	}
}

// TestFanout_ConcurrentLoggingNoRace exercises the handler from many
// goroutines so `go test -race` can catch shared-state mistakes.
func TestFanout_ConcurrentLoggingNoRace(t *testing.T) {
	logger, _, _ := newFanoutPair(slog.LevelInfo, slog.LevelDebug)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			logger.Info("concurrent", slog.Int("n", n))
		}(i)
	}
	wg.Wait()
}
