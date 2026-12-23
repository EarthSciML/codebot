package reconcile

import (
	"slices"
	"strings"
	"testing"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/store"
)

const bot = "codebot-user"

func policy() config.Policy {
	p := config.BuiltinPolicy()
	p.Scope.ForkOwnerAllowlist = []string{bot}
	return p
}

// cleanPR is a PR that is reviewed, green, and mergeable.
func cleanPR() model.PR {
	return model.PR{
		Repo: "o/r", Number: 7, Author: "alice", HeadRef: "feat", BaseRef: "main",
		Head:      model.Commit{OID: "head1111aaaa", Message: "feat: x"},
		Mergeable: model.MergeableOK,
		Checks:    []model.Check{{Name: "test", State: model.CheckSuccess}},
	}
}

func reviewedState() store.PRState {
	return store.PRState{Repo: "o/r", Number: 7, LastSeenHead: "head1111aaaa", LastReviewedSHA: "head1111aaaa"}
}

func input(mut ...func(*Input)) Input {
	in := Input{PR: cleanPR(), State: reviewedState(), Policy: policy(), BotUser: bot, Perm: model.PermWrite}
	for _, m := range mut {
		m(&in)
	}
	return in
}

func botFinding(id, sev string) model.Thread {
	return model.Thread{ID: id, Comments: []model.Comment{{Author: bot, Association: "NONE",
		Body: "**bug**\n<!-- codebot:severity=" + sev + " -->"}}}
}

func humanThread(id, assoc string) model.Thread {
	return model.Thread{ID: id, Comments: []model.Comment{{Author: "rev", Association: assoc, Body: "please fix"}}}
}

func TestDecide(t *testing.T) {
	cases := []struct {
		name     string
		in       Input
		want     Action
		reason   string // substring
		addLabel []string
		rmLabel  []string
		check    func(*testing.T, Decision)
	}{
		{name: "approve clean PR", in: input(), want: ActApprove,
			addLabel: []string{"bot approved"},
			check: func(t *testing.T, d Decision) {
				if d.State.ApprovedSHA != "head1111aaaa" || !d.StateChanged {
					t.Errorf("approved sha not recorded: %+v", d.State)
				}
			}},
		{name: "already approved", in: input(func(in *Input) {
			in.State.ApprovedSHA = "head1111aaaa"
			in.PR.Labels = []string{"Bot Approved"} // case-insensitive
		}), want: ActDone},
		{name: "new human commit removes approval and triggers review", in: input(func(in *Input) {
			in.State.ApprovedSHA = "head1111aaaa"
			in.State.Rounds, in.State.CIAttempts = 3, 2
			in.PR.Labels = []string{"bot approved"}
			in.PR.Head = model.Commit{OID: "head2222bbbb", Message: "more"}
		}), want: ActReview, reason: "new commits since head1111", rmLabel: []string{"bot approved"},
			addLabel: []string{"bot reviewing"},
			check: func(t *testing.T, d Decision) {
				if d.State.Rounds != 0 || d.State.CIAttempts != 0 || !d.ClearThreads {
					t.Errorf("human push should reset budget: %+v", d)
				}
				if d.State.LastSeenHead != "head2222bbbb" {
					t.Errorf("last seen head not updated")
				}
			}},
		{name: "bot commit keeps budget", in: input(func(in *Input) {
			in.State.Rounds = 2
			in.PR.Head = model.Commit{OID: "head3333", Message: "fix\n\nCodebot-Task: 12"}
		}), want: ActReview, check: func(t *testing.T, d Decision) {
			if d.State.Rounds != 2 || d.ClearThreads {
				t.Errorf("bot push must not reset budget: %+v", d)
			}
		}},
		{name: "first sight reviews", in: input(func(in *Input) { in.State = store.PRState{} }),
			want: ActReview, reason: "not reviewed"},

		// scope
		{name: "draft processed by default", in: input(func(in *Input) { in.PR.IsDraft = true }), want: ActApprove},
		{name: "draft skipped when disabled", in: input(func(in *Input) {
			in.PR.IsDraft = true
			in.Policy.Scope.ProcessDrafts = false
		}), want: ActSkip},
		{name: "unlisted fork skipped", in: input(func(in *Input) {
			in.PR.IsCrossRepo, in.PR.HeadOwner = true, "stranger"
			in.PR.Labels = []string{"bot approved"}
		}), want: ActSkip, reason: "stranger"},
		{name: "allowlisted fork ok", in: input(func(in *Input) {
			in.PR.IsCrossRepo, in.PR.HeadOwner = true, strings.ToUpper(bot)
		}), want: ActApprove},
		{name: "skip label", in: input(func(in *Input) { in.PR.Labels = []string{"bot skip"} }), want: ActSkip},
		{name: "ignored author", in: input(func(in *Input) {
			in.Policy.Scope.IgnoreAuthors = []string{"ALICE"}
		}), want: ActSkip},
		{name: "base branch filter", in: input(func(in *Input) {
			in.Policy.Scope.BaseBranches = []string{"release"}
		}), want: ActSkip},

		// conflicts
		{name: "conflict resolved first, even before review", in: input(func(in *Input) {
			in.PR.Mergeable = model.Conflicting
			in.State.LastReviewedSHA = ""
		}), want: ActResolveConflicts, addLabel: []string{"bot fixing"}},
		{name: "conflict cap", in: input(func(in *Input) {
			in.PR.Mergeable = model.Conflicting
			in.State.ConflictAttempts = 2
		}), want: ActMarkStuck, addLabel: []string{"bot conflicts stuck"}},
		{name: "conflict, read-only repo", in: input(func(in *Input) {
			in.PR.Mergeable = model.Conflicting
			in.Perm = model.PermRead
		}), want: ActWait, reason: "cannot push"},
		{name: "conflict, proactive off", in: input(func(in *Input) {
			in.PR.Mergeable = model.Conflicting
			in.Policy.Conflicts.Proactive = false
		}), want: ActWait, reason: "proactive is off"},
		{name: "mergeability unknown", in: input(func(in *Input) { in.PR.Mergeable = model.MergeUnknown }),
			want: ActWait, reason: "mergeability"},

		// threads
		{name: "bot finding needs fix", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "nit"), {ID: "T0", IsResolved: true}}
		}), want: ActFixReview, addLabel: []string{"bot fixing", "bot changes requested"},
			check: func(t *testing.T, d Decision) {
				if len(d.Threads) != 1 || d.Threads[0].ID != "T1" {
					t.Errorf("threads %+v", d.Threads)
				}
			}},
		{name: "nit not blocking when configured", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "nit")}
			in.Policy.Review.BlockingSeverities = []string{"blocking", "important"}
		}), want: ActApprove},
		{name: "human collaborator thread", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{humanThread("H1", "COLLABORATOR")}
		}), want: ActFixReview},
		{name: "drive-by contributor thread ignored", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{humanThread("H1", "CONTRIBUTOR")}
		}), want: ActApprove},
		{name: "no round cap by default", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
			in.State.Rounds = 30
		}), want: ActFixReview},
		{name: "optional round cap", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
			in.State.Rounds = 3
			in.Policy.Limits.MaxRounds = 3
		}), want: ActMarkStuck, reason: "after 3 fix round", addLabel: []string{"bot review stuck"}},
		{name: "declined thread blocks -> stuck", in: input(func(in *Input) {
			th := humanThread("H1", "OWNER")
			th.Comments = append(th.Comments, model.Comment{Author: bot, Body: "I disagree because…"})
			in.PR.Threads = []model.Thread{th}
			in.Threads = map[string]store.ThreadRecord{"H1": {ThreadID: "H1", Status: store.ThreadDeclined}}
		}), want: ActMarkStuck, reason: "declined"},
		{name: "human reply after decline reopens", in: input(func(in *Input) {
			th := humanThread("H1", "OWNER")
			th.Comments = append(th.Comments,
				model.Comment{Author: bot, Body: "I disagree"},
				model.Comment{Author: "rev", Association: "OWNER", Body: "no, really fix it"})
			in.PR.Threads = []model.Thread{th}
			in.Threads = map[string]store.ThreadRecord{"H1": {ThreadID: "H1", Status: store.ThreadDeclined}}
		}), want: ActFixReview},
		{name: "threads before CI", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "important")}
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
		}), want: ActFixReview},

		// CI
		{name: "failing CI", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}, {Name: "lint", State: model.CheckFailure}}
		}), want: ActFixCI, check: func(t *testing.T, d Decision) {
			if d.CISignature != "lint, test" {
				t.Errorf("signature %q", d.CISignature)
			}
		}},
		{name: "same CI failure after fix -> stuck", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
			in.State.LastCISignature, in.State.CIAttempts = "test", 1
		}), want: ActMarkStuck, reason: "same checks"},
		{name: "repeat check disabled -> retry", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
			in.State.LastCISignature, in.State.CIAttempts = "test", 1
			in.Policy.Limits.StuckOnRepeatedCISignature = false
		}), want: ActFixCI},
		{name: "CI attempt cap", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
			in.State.LastCISignature, in.State.CIAttempts = "other", 3
		}), want: ActMarkStuck, reason: "3 fix attempt"},
		{name: "ignored failing check", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "codecov/patch", State: model.CheckFailure}}
			in.Policy.CI.IgnoreChecks = []string{"^codecov/"}
		}), want: ActApprove},
		{name: "required check missing", in: input(func(in *Input) {
			in.Policy.CI.RequiredChecks = []string{"^build$"}
		}), want: ActWait, reason: "^build$"},
		{name: "pending check", in: input(func(in *Input) {
			in.PR.Checks = append(in.PR.Checks, model.Check{Name: "slow", State: model.CheckPending})
		}), want: ActWait, reason: "pending"},
		{name: "fix_failures off", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
			in.Policy.CI.FixFailures = false
		}), want: ActWait},

		// permissions / forks
		{name: "read-only repo still reviews", in: input(func(in *Input) {
			in.Perm = model.PermRead
			in.State.LastReviewedSHA = ""
		}), want: ActReview, check: func(t *testing.T, d Decision) {
			if !d.Labels.Empty() {
				t.Errorf("no labels without triage: %+v", d.Labels)
			}
		}},
		{name: "read-only repo cannot fix", in: input(func(in *Input) {
			in.Perm = model.PermRead
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
		}), want: ActWait, reason: "cannot push"},
		{name: "allowlisted fork of other owner without maintainer edits", in: input(func(in *Input) {
			in.Policy.Scope.ForkOwnerAllowlist = []string{"carol"}
			in.PR.IsCrossRepo, in.PR.HeadOwner = true, "carol"
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckFailure}}
		}), want: ActWait, reason: "cannot push"},

		// stuck / running
		{name: "stuck label present", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot review stuck", "bot approved"}
			in.State.StuckReason = "cap"
		}), want: ActStuck, rmLabel: []string{"bot approved"}},
		{name: "stuck label removed by human -> unstick", in: input(func(in *Input) {
			in.State.StuckReason, in.State.Rounds = "cap", 3
		}), want: ActApprove, check: func(t *testing.T, d Decision) {
			if d.State.StuckReason != "" || d.State.Rounds != 0 || !d.ClearThreads {
				t.Errorf("not unstuck: %+v", d.State)
			}
		}},
		{name: "stuck without label permission stays stuck", in: input(func(in *Input) {
			in.State.StuckReason = "cap"
			in.Perm = model.PermRead
		}), want: ActStuck},
		{name: "human push unsticks", in: input(func(in *Input) {
			in.State.StuckReason = "cap"
			in.Perm = model.PermRead
			in.PR.Head = model.Commit{OID: "new", Message: "human fix"}
		}), want: ActReview},
		{name: "running task waits and keeps label", in: input(func(in *Input) {
			in.Running = config.TaskReview
			in.State.LastReviewedSHA = ""
			in.PR.Labels = []string{"bot reviewing"}
		}), want: ActWait, reason: "review task running"},
		{name: "finished task label removed", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot fixing", "bot changes requested"}
		}), want: ActApprove, addLabel: []string{"bot approved"}, rmLabel: []string{"bot fixing", "bot changes requested"}},
		{name: "changes-requested label stays during re-review", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
			in.PR.Head = model.Commit{OID: "new", Message: "x\n\nCodebot-Task: 3"}
			in.PR.Labels = []string{"bot changes requested"}
		}), want: ActReview, addLabel: []string{"bot reviewing"}, check: func(t *testing.T, d Decision) {
			if slices.Contains(d.Labels.Remove, "bot changes requested") {
				t.Error("changes-requested label should stay while threads are open")
			}
		}},
		{name: "failing CI adds changes-requested", in: input(func(in *Input) {
			in.PR.Checks = []model.Check{{Name: "t", State: model.CheckFailure}}
		}), want: ActFixCI, addLabel: []string{"bot changes requested"}},
		{name: "stuck clears changes-requested", in: input(func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
			in.State.Rounds = 3
			in.Policy.Limits.MaxRounds = 3
			in.PR.Labels = []string{"bot changes requested"}
		}), want: ActMarkStuck, rmLabel: []string{"bot changes requested"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := Decide(c.in)
			if d.Action != c.want {
				t.Fatalf("action = %s (%s), want %s", d.Action, d.Reason, c.want)
			}
			if c.reason != "" && !strings.Contains(d.Reason, c.reason) {
				t.Errorf("reason %q does not contain %q", d.Reason, c.reason)
			}
			for _, l := range c.addLabel {
				if !slices.Contains(d.Labels.Add, l) {
					t.Errorf("labels.add %v missing %q", d.Labels.Add, l)
				}
			}
			for _, l := range c.rmLabel {
				if !slices.Contains(d.Labels.Remove, l) {
					t.Errorf("labels.remove %v missing %q", d.Labels.Remove, l)
				}
			}
			if c.check != nil {
				c.check(t, d)
			}
		})
	}
}

func TestDecideIsIdempotent(t *testing.T) {
	in := input(func(in *Input) { in.PR.Head = model.Commit{OID: "zzz", Message: "x"} })
	d1 := Decide(in)
	in.State = d1.State
	d2 := Decide(in)
	if d2.Action != d1.Action || d2.StateChanged {
		t.Errorf("second pass changed things: %+v vs %+v", d1, d2)
	}
}

func TestFindingSeverity(t *testing.T) {
	if s := FindingSeverity("x\n<!-- codebot:severity=important -->\n"); s != "important" {
		t.Errorf("got %q", s)
	}
	if s := FindingSeverity("plain"); s != "" {
		t.Errorf("got %q", s)
	}
}

func TestProgressLabelForNextTask(t *testing.T) {
	in := input(func(in *Input) {
		in.PR.Head = model.Commit{OID: "fix", Message: "x\n\nCodebot-Task: 3"}
		in.PR.Labels = []string{"bot changes requested", "bot fixing"}
	})
	d := Decide(in)
	if d.Action != ActReview {
		t.Fatalf("action %s", d.Action)
	}
	if !slices.Contains(d.Labels.Add, "bot reviewing") {
		t.Error("next task's progress label should be added before it starts")
	}
	if !slices.Contains(d.Labels.Remove, "bot changes requested") || !slices.Contains(d.Labels.Remove, "bot fixing") {
		t.Errorf("stale labels not removed: %+v", d.Labels)
	}
}

func TestWaitingForCILabel(t *testing.T) {
	pending := []model.Check{{Name: "slow", State: model.CheckPending}}
	d := Decide(input(func(in *Input) { in.PR.Checks = pending }))
	if d.Action != ActWait || !d.WaitingForCI || !slices.Contains(d.Labels.Add, "bot waiting for CI") {
		t.Errorf("want waiting-for-CI: %+v", d)
	}
	// Blocked threads mean CI isn't the only thing left.
	d = Decide(input(func(in *Input) {
		in.PR.Checks = pending
		th := humanThread("H1", "OWNER")
		th.Comments = append(th.Comments, model.Comment{Author: bot, Body: "no"})
		in.PR.Threads = []model.Thread{th}
		in.Threads = map[string]store.ThreadRecord{"H1": {ThreadID: "H1", Status: store.ThreadDeclined}}
	}))
	if d.WaitingForCI {
		t.Error("declined threads also block approval")
	}
	// Label comes off once checks finish.
	d = Decide(input(func(in *Input) { in.PR.Labels = []string{"bot waiting for CI"} }))
	if d.Action != ActApprove || !slices.Contains(d.Labels.Remove, "bot waiting for CI") {
		t.Errorf("label should be removed: %+v", d.Labels)
	}
	// Disabled by empty name.
	d = Decide(input(func(in *Input) {
		in.PR.Checks = pending
		in.Policy.Labels.WaitingForCI = ""
	}))
	if len(d.Labels.Add) != 0 {
		t.Errorf("disabled label added: %+v", d.Labels)
	}
}

func TestLaterRoundFindingsAdvisory(t *testing.T) {
	later := func(in *Input) { in.Policy.Review.LaterRoundBlockingSeverities = []string{"blocking"} }
	marked := func(id, sev string, round int) model.Thread {
		th := botFinding(id, sev)
		th.Comments[0].Body += "<!-- codebot:round=" + string(rune('0'+round)) + " -->"
		return th
	}
	legacy := func(id, sev string, review int64) model.Thread {
		th := botFinding(id, sev)
		th.Comments[0].ReviewID = review
		return th
	}
	cases := []struct {
		name    string
		threads []model.Thread
		want    Action
	}{
		{"round-1 important blocks", []model.Thread{marked("a", "important", 1)}, ActFixReview},
		{"round-2 important is advisory", []model.Thread{marked("a", "important", 2), marked("b", "nit", 3)}, ActApprove},
		{"round-2 blocking blocks", []model.Thread{marked("a", "blocking", 2)}, ActFixReview},
		{"legacy: first review blocks", []model.Thread{legacy("a", "important", 10), legacy("b", "nit", 20)}, ActFixReview},
		{"legacy: later review advisory", []model.Thread{legacy("b", "important", 20), legacy("c", "blocking", 10)}, ActFixReview},
		{"unmarked without review id counts as round 1", []model.Thread{botFinding("a", "nit")}, ActFixReview},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := input(later, func(in *Input) { in.PR.Threads = c.threads })
			d := Decide(in)
			if d.Action != c.want {
				t.Fatalf("got %s (%s), want %s", d.Action, d.Reason, c.want)
			}
			if c.want == ActFixReview {
				for _, th := range d.Threads {
					if th.ID == "b" {
						t.Errorf("advisory thread b was scheduled for fixing")
					}
				}
			}
		})
	}
	// With the built-in default every round blocks on everything.
	in := input(func(in *Input) { in.PR.Threads = []model.Thread{marked("a", "nit", 4)} })
	if d := Decide(in); d.Action != ActFixReview {
		t.Errorf("default policy: got %s, want fix-review", d.Action)
	}
}

func TestMaintainerAnswers(t *testing.T) {
	reply := func(th model.Thread, assoc string) model.Thread {
		th.Comments = append(th.Comments, model.Comment{Author: bot, Body: "🙋 Needs a maintainer's decision."},
			model.Comment{Author: "someone", Association: assoc, Body: "go with option B"})
		return th
	}
	stuckOn := func(th model.Thread, status store.ThreadStatus) func(*Input) {
		return func(in *Input) {
			in.PR.Threads = []model.Thread{th}
			in.PR.Labels = []string{"bot review stuck"}
			in.State.StuckReason, in.State.Rounds = "1 unresolved thread(s) the bot declined or flagged for a human", 4
			in.Threads = map[string]store.ThreadRecord{th.ID: {ThreadID: th.ID, Status: status}}
		}
	}
	t.Run("maintainer reply unsticks and fixes", func(t *testing.T) {
		d := Decide(input(stuckOn(reply(botFinding("a", "blocking"), "MEMBER"), store.ThreadNeedsHuman)))
		if d.Action != ActFixReview || !slices.Contains(d.Unstuck, store.TrackReview) || !d.ClearThreads || d.State.StuckReason != "" || d.State.Rounds != 0 {
			t.Fatalf("got %s unstuck=%v clear=%v state=%+v", d.Action, d.Unstuck, d.ClearThreads, d.State)
		}
		if !slices.Contains(d.Labels.Remove, "bot review stuck") {
			t.Errorf("stuck label not removed: %+v", d.Labels)
		}
	})
	t.Run("outsider reply does nothing", func(t *testing.T) {
		d := Decide(input(stuckOn(reply(botFinding("a", "blocking"), "NONE"), store.ThreadNeedsHuman)))
		if d.Action != ActStuck || len(d.Unstuck) > 0 {
			t.Fatalf("got %s unstuck=%v", d.Action, d.Unstuck)
		}
	})
	t.Run("maintainer resolving a declined thread unsticks", func(t *testing.T) {
		th := botFinding("a", "blocking")
		th.IsResolved = true
		d := Decide(input(stuckOn(th, store.ThreadDeclined)))
		if !slices.Contains(d.Unstuck, store.TrackReview) || d.Action != ActApprove {
			t.Fatalf("got %s unstuck=%v", d.Action, d.Unstuck)
		}
	})
	t.Run("outsider reply doesn't reopen a fixed thread", func(t *testing.T) {
		th := reply(botFinding("a", "blocking"), "CONTRIBUTOR")
		d := Decide(input(func(in *Input) {
			in.PR.Threads = []model.Thread{th}
			in.Threads = map[string]store.ThreadRecord{"a": {ThreadID: "a", Status: store.ThreadDeclined}}
		}))
		if d.Action == ActFixReview {
			t.Fatalf("outsider reply reopened the thread: %s", d.Action)
		}
	})
}

func TestIndependentStuckTracks(t *testing.T) {
	failing := []model.Check{{Name: "test", State: model.CheckFailure}}
	reviewStuck := func(in *Input) {
		in.PR.Labels = append(in.PR.Labels, "bot review stuck")
		in.State.StuckReason = "not converging"
		in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
	}
	cases := []struct {
		name   string
		in     Input
		want   Action
		add    []string
		remove []string
		check  func(*testing.T, Decision)
	}{
		{name: "review stuck still fixes CI", in: input(reviewStuck, func(in *Input) { in.PR.Checks = failing }),
			want: ActFixCI},
		{name: "review stuck still resolves conflicts", in: input(reviewStuck, func(in *Input) { in.PR.Mergeable = model.Conflicting }),
			want: ActResolveConflicts},
		{name: "review stuck skips new commits' review", in: input(reviewStuck, func(in *Input) {
			in.PR.Head = model.Commit{OID: "new", Message: "fix ci\n\nCodebot-Task: 9"}
		}), want: ActStuck},
		{name: "review stuck never approves", in: input(reviewStuck), want: ActStuck,
			check: func(t *testing.T, d Decision) {
				if slices.Contains(d.Labels.Add, "bot approved") || slices.Contains(d.Labels.Remove, "bot review stuck") {
					t.Errorf("labels %+v", d.Labels)
				}
			}},
		{name: "CI stuck still fixes review threads", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot CI stuck"}
			in.State.StuckCIReason = "same checks"
			in.PR.Checks = failing
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
		}), want: ActFixReview},
		{name: "CI stuck clears when checks pass", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot CI stuck"}
			in.State.StuckCIReason, in.State.CIAttempts = "same checks", 3
		}), want: ActApprove, remove: []string{"bot CI stuck"}, check: func(t *testing.T, d Decision) {
			if d.State.StuckCIReason != "" || d.State.CIAttempts != 0 {
				t.Errorf("state %+v", d.State)
			}
		}},
		{name: "CI stuck stays while checks pending", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot CI stuck"}
			in.State.StuckCIReason = "same checks"
			in.PR.Checks = []model.Check{{Name: "test", State: model.CheckPending}}
		}), want: ActWait, check: func(t *testing.T, d Decision) {
			if d.WaitingForCI || slices.Contains(d.Labels.Remove, "bot CI stuck") {
				t.Errorf("waiting=%v labels=%+v", d.WaitingForCI, d.Labels)
			}
		}},
		{name: "conflicts stuck still fixes CI", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot conflicts stuck"}
			in.State.StuckConflictsReason = "persists"
			in.PR.Mergeable = model.Conflicting
			in.PR.Checks = failing
		}), want: ActFixCI},
		{name: "conflicts stuck clears when mergeable", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot conflicts stuck"}
			in.State.StuckConflictsReason, in.State.ConflictAttempts = "persists", 2
		}), want: ActApprove, remove: []string{"bot conflicts stuck"}},
		{name: "marking CI stuck adds only the CI label", in: input(func(in *Input) {
			in.PR.Checks = failing
			in.State.LastCISignature, in.State.CIAttempts = "test", 1
		}), want: ActMarkStuck, add: []string{"bot CI stuck"}, check: func(t *testing.T, d Decision) {
			if d.StuckTrack != store.TrackCI || d.State.StuckCIReason == "" || d.State.StuckReason != "" {
				t.Errorf("track %s state %+v", d.StuckTrack, d.State)
			}
		}},
		{name: "human push clears every track", in: input(func(in *Input) {
			in.PR.Labels = []string{"bot CI stuck", "bot review stuck"}
			in.State.StuckReason, in.State.StuckCIReason = "x", "y"
			in.PR.Head = model.Commit{OID: "new", Message: "human"}
		}), want: ActReview, remove: []string{"bot CI stuck", "bot review stuck"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := Decide(c.in)
			if d.Action != c.want {
				t.Fatalf("action = %s (%s), want %s", d.Action, d.Reason, c.want)
			}
			for _, l := range c.add {
				if !slices.Contains(d.Labels.Add, l) {
					t.Errorf("labels.add %v missing %q", d.Labels.Add, l)
				}
			}
			for _, l := range c.remove {
				if !slices.Contains(d.Labels.Remove, l) {
					t.Errorf("labels.remove %v missing %q", d.Labels.Remove, l)
				}
			}
			if c.check != nil {
				c.check(t, d)
			}
		})
	}
}

func TestRunHeldCI(t *testing.T) {
	trailer := policy().Commit.Trailer
	held := func(in *Input) {
		in.Policy.CI.SkipDuringReview = true
		in.PR.Head.Message = "fix: x\n\n" + SkipCIMarker + " (codebot runs CI later)\n\n" + trailer + ": 12"
		in.PR.Checks = nil // Actions didn't run
	}
	cases := []struct {
		name string
		in   Input
		want Action
	}{
		{"reviews done: run the held CI", input(held), ActRunCI},
		{"held commit not reviewed yet", input(held, func(in *Input) { in.State.LastReviewedSHA = "older" }), ActReview},
		{"review findings left to fix", input(held, func(in *Input) {
			in.PR.Threads = []model.Thread{botFinding("T1", "blocking")}
		}), ActFixReview},
		{"review stuck: run the held CI", input(held, func(in *Input) {
			in.State.StuckReason = "not improving"
			in.PR.Labels = []string{"bot review stuck"}
		}), ActRunCI},
		{"a human's [skip ci] is respected", input(held, func(in *Input) {
			in.PR.Head.Message = "docs " + SkipCIMarker
		}), ActApprove}, // as for any PR without checks; codebot doesn't start CI
		{"setting off", input(held, func(in *Input) { in.Policy.CI.SkipDuringReview = false }), ActApprove},
		{"cannot push", input(held, func(in *Input) {
			in.PR.IsCrossRepo, in.PR.HeadOwner, in.PR.MaintainerCanModify = true, "someone", false
			in.Policy.Scope.ForkOwnerAllowlist = append(in.Policy.Scope.ForkOwnerAllowlist, "someone")
		}), ActWait},
		{"conflicts come first", input(held, func(in *Input) { in.PR.Mergeable = model.Conflicting }), ActResolveConflicts},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.in)
			if d.Action != tc.want {
				t.Errorf("action = %s (%s), want %s", d.Action, d.Reason, tc.want)
			}
		})
	}
}

func TestHeldPR(t *testing.T) {
	held := func(in *Input) { in.Held = "depends on o/r#1" }
	failing := []model.Check{{Name: "test", State: model.CheckFailure}}
	for name, mut := range map[string]func(*Input){
		"review":     func(in *Input) { in.State.LastReviewedSHA = "" },
		"conflict":   func(in *Input) { in.PR.Mergeable = model.Conflicting },
		"fix-review": func(in *Input) { in.PR.Threads = []model.Thread{botFinding("T1", "blocking")} },
		"fix-ci":     func(in *Input) { in.PR.Checks = failing },
		"mark-stuck": func(in *Input) { in.PR.Checks, in.State.CIAttempts = failing, 3 },
		"run-ci": func(in *Input) {
			in.Policy.CI.SkipDuringReview = true
			in.PR.Head.Message = "fix [skip ci]\n\nCodebot-Task: 3"
		},
	} {
		in := input(mut, func(in *Input) { in.PR.Labels = []string{"bot reviewing"} })
		if d := Decide(in); d.Action == ActWait {
			t.Errorf("%s: should act when not held", name)
		}
		held(&in)
		d := Decide(in)
		if d.Action != ActWait || d.Reason != in.Held {
			t.Errorf("%s: got %s (%s), want wait", name, d.Action, d.Reason)
		}
		if d.State.StuckCIReason != "" || !slices.Contains(d.Labels.Remove, "bot reviewing") {
			t.Errorf("%s: state %+v labels %+v", name, d.State, d.Labels)
		}
	}
	// A human push still resets the budget, and finished PRs stay approved.
	in := input(held, func(in *Input) { in.State.CIAttempts = 2; in.PR.Head = model.Commit{OID: "new", Message: "x"} })
	if d := Decide(in); d.Action != ActWait || d.State.CIAttempts != 0 || !d.ClearThreads || !d.StateChanged {
		t.Errorf("human push while held: %+v", d)
	}
	if d := Decide(input(held)); d.Action != ActApprove {
		t.Errorf("clean held PR: %s", d.Action)
	}
}

func TestHeldCIDoesNotUnstickCI(t *testing.T) {
	in := input(func(in *Input) {
		in.Policy.CI.SkipDuringReview = true
		in.State.StuckCIReason = "failing"
		in.PR.Labels = []string{"bot CI stuck"}
		in.PR.Head.Message = "Merge main\n\n" + SkipCIMarker + "\n\nCodebot-Task: 12"
	})
	if d := Decide(in); d.Action != ActRunCI || d.State.StuckCIReason == "" {
		t.Errorf("got %s, stuck %q", d.Action, d.State.StuckCIReason)
	}
}

func TestWaitingForDependencyLabel(t *testing.T) {
	const label = "codebot waiting for dependency"
	dep := func(in *Input) { in.Held, in.Dependency = "depends on o/r#1", true }
	unreviewed := func(in *Input) { in.State.LastReviewedSHA = "" }
	labelled := func(in *Input) { in.PR.Labels = []string{label} }
	if d := Decide(input(dep, unreviewed)); !slices.Contains(d.Labels.Add, label) {
		t.Errorf("label not added: %+v", d.Labels)
	}
	if d := Decide(input(unreviewed, labelled)); !slices.Contains(d.Labels.Remove, label) {
		t.Errorf("label not removed once the dependency is gone: %+v", d.Labels)
	}
	// Merely waiting for the graph to be made isn't a dependency.
	if d := Decide(input(unreviewed, func(in *Input) { in.Held = "waiting for the graph" })); slices.Contains(d.Labels.Add, label) {
		t.Errorf("label added without a dependency: %+v", d.Labels)
	}
	if d := Decide(input(dep, unreviewed, func(in *Input) { in.Policy.Labels.WaitingForDependency = "" })); slices.Contains(d.Labels.Add, "") {
		t.Error("disabled label used")
	}
}

func TestApprovalGate(t *testing.T) {
	gated := func(in *Input) {
		in.Policy.CI.SkipDuringReview, in.Policy.CI.ApprovalEnvironment = true, "pr-ci"
		in.PR.Checks = []model.Check{{Name: "CI approval (Lint)", State: model.CheckPending, Conclusion: "WAITING"}}
	}
	for _, tc := range []struct {
		name string
		mut  func(*Input)
		want Action
	}{
		{"reviewed: approve", func(*Input) {}, ActRunCI},
		{"approving needs no push access to the fork", func(in *Input) {
			in.PR.IsCrossRepo, in.PR.HeadOwner, in.PR.MaintainerCanModify = true, "someone", false
			in.Policy.Scope.ForkOwnerAllowlist = []string{"someone"}
		}, ActRunCI},
		{"human push not reviewed", func(in *Input) { in.PR.Head = model.Commit{OID: "new", Message: "x"} }, ActReview},
		{"review stuck", func(in *Input) {
			in.State.StuckReason, in.PR.Labels = "not improving", []string{"bot review stuck"}
		}, ActRunCI},
		{"waiting for another PR", func(in *Input) { in.Held = "depends on o/r#1" }, ActWait},
		{"already approved: ordinary pending checks", func(in *Input) { in.PR.Checks[0].Conclusion = "IN_PROGRESS" }, ActWait},
	} {
		if d := Decide(input(gated, tc.mut)); d.Action != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, d.Action, d.Reason, tc.want)
		}
	}
}

// A repo that just switched to the approval gate may have codebot [skip ci]
// heads: they have no checks, but must get CI before approval.
func TestSkippedHeadAfterSwitchToGate(t *testing.T) {
	in := input(func(in *Input) {
		in.Policy.CI.SkipDuringReview, in.Policy.CI.ApprovalEnvironment = false, "pr-ci"
		in.PR.Head.Message = "fix\n\n" + SkipCIMarker + "\n\nCodebot-Task: 12"
		in.PR.Checks = nil
	})
	if d := Decide(in); d.Action != ActRunCI || CIWaiting(in.PR, in.Policy.CI) {
		t.Errorf("got %s, want run-ci by empty commit", d.Action)
	}
}
