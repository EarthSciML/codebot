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

func TestPaceWait(t *testing.T) {
	poll := 90 * time.Second
	for _, tc := range []struct {
		name                     string
		cost, remaining, reserve int
		untilReset               time.Duration
		want                     time.Duration
		pause                    bool
	}{
		{"plenty of budget", 4, 4000, 500, time.Hour, poll, false},
		{"unknown cost", 0, 10, 500, time.Hour, poll, false},
		// 600-500 = 100 usable points, 10 a pass: 10 passes over 30 minutes.
		{"tight budget stretches the wait", 10, 600, 500, 30 * time.Minute, 3 * time.Minute, false},
		{"nothing left: wait for the reset", 10, 505, 500, 20 * time.Minute, 20*time.Minute + 5*time.Second, true},
	} {
		got, pause := paceWait(poll, tc.cost, tc.remaining, tc.untilReset, tc.reserve)
		if got != tc.want || pause != tc.pause {
			t.Errorf("%s: paceWait = %v, %v; want %v, %v", tc.name, got, pause, tc.want, tc.pause)
		}
	}
}
