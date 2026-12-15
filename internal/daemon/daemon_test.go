package daemon

import (
	"testing"
	"time"
)

func TestSortCandidatesIsFair(t *testing.T) {
	t0 := time.Now()
	cs := []candidate{
		{key: "a/x#1 just finished a task", since: t0.Add(10 * time.Minute), lastRun: t0.Add(9 * time.Minute)},
		{key: "a/x#2 waited long", since: t0},
		{key: "b/y#3 same wait, never run", since: t0.Add(time.Minute)},
		{key: "b/y#4 same wait, ran before", since: t0.Add(time.Minute), lastRun: t0.Add(-time.Hour)},
	}
	sortCandidates(cs)
	want := []string{"a/x#2 waited long", "b/y#3 same wait, never run", "b/y#4 same wait, ran before", "a/x#1 just finished a task"}
	for i, w := range want {
		if cs[i].key != w {
			t.Fatalf("position %d: got %q want %q", i, cs[i].key, w)
		}
	}
}
