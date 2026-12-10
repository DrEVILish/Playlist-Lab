package db

import (
	"path/filepath"
	"testing"
)

func TestFailInterruptedScheduleExecutions(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	u, err := CreateUser(sqlDB, "plex-s", "alice", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sched, err := CreateSchedule(sqlDB, u.ID, 0, 0, "mix_generation", "daily", "2026-01-01", `{}`)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	orphan, _ := CreateScheduleExecution(sqlDB, sched.ID, u.ID, "Orphan")
	done, _ := CreateScheduleExecution(sqlDB, sched.ID, u.ID, "Done")
	if err := CompleteScheduleExecution(sqlDB, done, "success", 3, 0, ""); err != nil {
		t.Fatal(err)
	}

	n, err := FailInterruptedScheduleExecutions(sqlDB)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v, want 1/nil", n, err)
	}
	status := func(id int64) string {
		var s string
		if err := sqlDB.QueryRow("SELECT status FROM schedule_executions WHERE id = ?", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := status(orphan); got != "failed" {
		t.Errorf("orphan status = %q, want failed", got)
	}
	if got := status(done); got != "success" {
		t.Errorf("completed status = %q, want success", got)
	}
}
