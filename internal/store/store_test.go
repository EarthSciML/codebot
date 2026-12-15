package store

import (
	"path/filepath"
	"testing"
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
