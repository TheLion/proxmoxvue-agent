// Package logging provides a slog.Handler that fans one log record out
// to multiple child handlers, each carrying its own level threshold.
// The agent uses it to drive a compact stderr stream and a verbose
// file stream from a single slog.Default() (#1637).
package logging

import (
	"context"
	"log/slog"
)

// FanoutHandler forwards every record to each child handler that has the
// record's level enabled.
//
// Enabled() is the OR of the children: as long as one child wants a
// given level, slog must not drop the record upstream — otherwise it
// never reaches Handle() where the per-child routing happens.
type FanoutHandler struct {
	handlers []slog.Handler
}

// NewFanout builds a FanoutHandler over the given child handlers. Order
// is irrelevant — every enabled child receives the record.
func NewFanout(handlers ...slog.Handler) *FanoutHandler {
	return &FanoutHandler{handlers: handlers}
}

func (f *FanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

// Handle routes the record to every child that has its level enabled.
// Best-effort: a failing child does not block the others; the first
// error is returned so slog's own fallback path can surface it. Each
// child receives an independent r.Clone() so a handler that mutates its
// record (AddAttrs) cannot corrupt the shared attr backing array.
func (f *FanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var firstErr error
	for _, h := range f.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		if err := h.Handle(ctx, r.Clone()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (f *FanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	copies := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		copies[i] = h.WithAttrs(attrs)
	}
	return &FanoutHandler{handlers: copies}
}

func (f *FanoutHandler) WithGroup(name string) slog.Handler {
	copies := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		copies[i] = h.WithGroup(name)
	}
	return &FanoutHandler{handlers: copies}
}
