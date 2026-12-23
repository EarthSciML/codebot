package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	st, err := s.PR("o/a", 1)
	if err != nil || st.Repo != "o/a" || st.Number != 1 || st.Rounds != 0 {
		t.Fatalf("zero state: %+v %v", st, err)
	}
	st.LastReviewedSHA, st.Rounds, st.StuckReason = "abc", 2, "cap"
	if err := s.SavePR(st); err != nil {
		t.Fatal(err)
	}
	st.Rounds = 3
	if err := s.SavePR(st); err != nil {
		t.Fatal(err)
	}
	got, _ := s.PR("o/a", 1)
	if got.LastReviewedSHA != "abc" || got.Rounds != 3 || got.StuckReason != "cap" {
		t.Errorf("got %+v", got)
	}

	if err := s.SaveThread("o/a", 1, ThreadRecord{ThreadID: "T1", Status: ThreadDeclined, Note: "n"}); err != nil {
		t.Fatal(err)
	}
	th, _ := s.Threads("o/a", 1)
	if th["T1"].Status != ThreadDeclined {
		t.Errorf("threads %+v", th)
	}

	id, err := s.StartTask("o/a", 1, "review", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.AbortRunning("restart"); n != 1 {
		t.Errorf("aborted %d", n)
	}
	tasks, _ := s.RecentTasks(10)
	if len(tasks) != 1 || tasks[0].ID != id || tasks[0].Status != TaskAborted {
		t.Errorf("tasks %+v", tasks)
	}

	ro, err := OpenReadOnly(path)
	if err != nil || ro == nil {
		t.Fatalf("read-only open: %v", err)
	}
	ro.Close()
	if ro, err := OpenReadOnly(filepath.Join(t.TempDir(), "missing.db")); ro != nil || err != nil {
		t.Errorf("missing db: %v %v", ro, err)
	}
}

func TestResetFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		id, _ := s.StartTask("o/r", 1, "fix-review", "h")
		s.FinishTask(id, TaskFailed, "")
	}
	s.db.Exec(`UPDATE tasks SET started_at = started_at - 60`)
	if n, _ := s.ConsecutiveFailures("o/r", 1, "fix-review", "h"); n != 2 {
		t.Fatalf("before reset: %d failures, want 2", n)
	}
	if err := s.ResetFailures("o/r", 1); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.ConsecutiveFailures("o/r", 1, "fix-review", "h"); n != 0 {
		t.Fatalf("after reset: %d failures, want 0", n)
	}
	// Reopening must not fail on the already-added column.
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func TestCISpeedCheckedUntil(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.CISpeedCheckedUntil("o/r"); err != nil || !got.IsZero() {
		t.Fatalf("fresh: %v %v", got, err)
	}
	for _, ts := range []int64{1000, 2000} {
		if err := s.SetCISpeedCheckedUntil("o/r", time.Unix(ts, 0)); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.CISpeedCheckedUntil("o/r"); got.Unix() != ts {
			t.Fatalf("got %v want %d", got, ts)
		}
	}
}

func TestGraph(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if b, err := s.Graph(); err != nil || b != nil {
		t.Fatalf("empty store: %q %v", b, err)
	}
	for _, g := range []string{`{"a":1}`, `{"a":2}`} {
		if err := s.SaveGraph([]byte(g)); err != nil {
			t.Fatal(err)
		}
		if b, err := s.Graph(); err != nil || string(b) != g {
			t.Fatalf("got %q %v, want %s", b, err, g)
		}
	}
}
