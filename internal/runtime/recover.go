package runtime

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// RecoverGoroutine is a defer-able panic recovery for long-lived
// goroutines. Logs at ERROR with stack-trace, then swallows. Wrap
// every top-level goroutine in production code with:
//
//	go func() {
//	    defer RecoverGoroutine("name-of-loop")
//	    ...
//	}()
//
// Without this, a panic in a third-party library or a malformed
// payload crashes the whole agent (I2).
func RecoverGoroutine(name string) {
	if r := recover(); r != nil {
		slog.Error("goroutine panic recovered",
			"goroutine", name,
			"panic", fmt.Sprintf("%v", r),
			"stack", string(debug.Stack()))
	}
}
