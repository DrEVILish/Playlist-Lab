package logging

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"runtime"
	"time"
)

// Check logs an error the caller deliberately carries on after, so the
// failure still leaves a trace. "No rows" is an answer, not a failure.
func Check(err error) { check(err) }

// Value returns v and logs err like Check, for calls whose zero value is an
// acceptable fallback: Value(db.IsAdmin(conn, id)).
func Value[T any](v T, err error) T {
	check(err)
	return v
}

// Value2 is Value for calls returning two values and an error.
func Value2[A, B any](a A, b B, err error) (A, B) {
	check(err)
	return a, b
}

func check(err error) {
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return
	}
	level := slog.LevelWarn
	if errors.Is(err, context.Canceled) {
		level = slog.LevelDebug
	}
	h := slog.Default().Handler()
	if !h.Enabled(context.Background(), level) {
		return
	}
	// Skip Callers, check and its exported wrapper, so the log names the
	// line that ignored the error.
	var pcs [1]uintptr
	runtime.Callers(3, pcs[:])
	rec := slog.NewRecord(time.Now(), level, "continuing after error", pcs[0])
	rec.Add("error", err)
	_ = h.Handle(context.Background(), rec)
}
