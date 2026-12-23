// Package reconcile decides what codebot should do next for one PR.
//
// Decide is a pure function of the PR snapshot, codebot's stored state and the
// repo policy. It is level-triggered: calling it again after a restart or a
// missed poll gives the same answer, so nothing depends on seeing events.
package reconcile

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/store"
)

// Action is what to do next.
type Action string

const (
	ActSkip             Action = "skip"   // PR is out of scope
	ActStuck            Action = "stuck"  // nothing to do: stuck on every track with work left
	ActWait             Action = "wait"   // nothing to do until something changes
	ActDone             Action = "done"   // approved at this head; nothing to do
	ActReview           Action = "review" // run a review task
	ActFixReview        Action = "fix-review"
	ActFixCI            Action = "fix-ci"
	ActResolveConflicts Action = "resolve-conflicts"
	ActApprove          Action = "approve"    // add the approved label
	ActMarkStuck        Action = "mark-stuck" // mark one track stuck: label + comment
	ActRunCI            Action = "run-ci"     // push an empty commit to run CI held back during review
)

// IsTask reports whether the action starts a codex task.
func (a Action) IsTask() bool {
	switch a {
	case ActReview, ActFixReview, ActFixCI, ActResolveConflicts:
		return true
	}
	return false
}

// SeverityMarker is embedded (as an HTML comment) in every finding codebot
// posts, so later passes know the finding's severity.
const SeverityMarker = "codebot:severity="

var severityRE = regexp.MustCompile(`<!--\s*codebot:severity=([a-z]+)\s*-->`)

// FindingSeverity extracts the severity marker from a comment body, or "".
func FindingSeverity(body string) string {
	if m := severityRE.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return ""
}

// RoundMarker is embedded in every finding codebot posts: the review round
// (1 = first review since the last human push) it came from.
const RoundMarker = "codebot:round="

var roundRE = regexp.MustCompile(`<!--\s*codebot:round=([0-9]+)\s*-->`)

// FindingRound extracts the round marker from a comment body, or 0.
func FindingRound(body string) int {
	if m := roundRE.FindStringSubmatch(body); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// Input is everything Decide looks at.
type Input struct {
	PR      model.PR
	State   store.PRState
	Threads map[string]store.ThreadRecord
	Policy  config.Policy
	BotUser string
	Perm    model.Permission
	Running string // kind of the task currently running for this PR, or ""
	Held    string // why the PR must wait for other PRs (dependency graph), or ""
	// Dependency: the PR depends on an open PR (Held is also set while the graph is being made).
	Dependency bool
}

// LabelPlan lists label changes to apply.
type LabelPlan struct {
	Add, Remove []string
}

func (l LabelPlan) Empty() bool { return len(l.Add) == 0 && len(l.Remove) == 0 }

// Decision is Decide's output.
type Decision struct {
	Action       Action
	Reason       string
	Threads      []model.Thread // for fix-review: threads to address
	FailedChecks []model.Check  // for fix-ci
	CISignature  string         // for fix-ci: identifies this failure set
	State        store.PRState  // state to persist (may equal Input.State)
	StateChanged bool
	ClearThreads bool          // forget thread records (human push / review unstuck)
	StuckTrack   store.Track   // for mark-stuck: the track to mark
	Unstuck      []store.Track // tracks unstuck by this decision: remove their labels
	WaitingForCI bool          // only pending/missing checks stand between the PR and approval
	Labels       LabelPlan
}

// Decide computes the next action for a PR.
func Decide(in Input) Decision {
	d := decide(in)
	if in.Held != "" && (d.Action.IsTask() || d.Action == ActRunCI) {
		d = Decision{Action: ActWait, Reason: in.Held, State: d.State, ClearThreads: d.ClearThreads, Unstuck: d.Unstuck}
	}
	d.StateChanged = d.State != in.State
	d.Labels = PlanLabels(in, d)
	return d
}

// StuckLabel is the label of a track.
func StuckLabel(l config.Labels, t store.Track) string {
	switch t {
	case store.TrackCI:
		return l.StuckCI
	case store.TrackConflicts:
		return l.StuckConflicts
	}
	return l.StuckReview
}

// TrackOf is the track a task kind belongs to.
func TrackOf(a Action) store.Track {
	switch a {
	case ActFixCI:
		return store.TrackCI
	case ActResolveConflicts:
		return store.TrackConflicts
	}
	return store.TrackReview
}

// isStuck reports whether a track is stuck: by codebot's state, or because
// its label is on (a human may add one to stop that kind of work).
func isStuck(in Input, st store.PRState, t store.Track, unstuck []store.Track) bool {
	if st.Stuck(t) != "" {
		return true
	}
	return in.Perm.CanLabel() && in.PR.HasLabel(StuckLabel(in.Policy.Labels, t)) && !slices.Contains(unstuck, t)
}

func decide(in Input) Decision {
	pr, pol := in.PR, in.Policy
	st := in.State
	d := Decision{State: st}

	if why := ineligible(in); why != "" {
		return Decision{Action: ActSkip, Reason: why, State: st}
	}
	head := pr.Head.OID
	failed, pendingChecks, missing := evalChecks(pr.Checks, pol.CI)

	// --- bookkeeping: human pushes and unsticking ---
	if st.LastSeenHead != head {
		if st.LastSeenHead != "" && !pr.Head.HasTrailer(pol.Commit.Trailer) {
			// A human (or GitHub's "update branch") pushed: a fresh start on every track.
			st = resetBudget(st)
			d.ClearThreads = true
			for _, t := range store.Tracks {
				if pr.HasLabel(StuckLabel(pol.Labels, t)) {
					d.Unstuck = append(d.Unstuck, t)
				}
			}
		}
		st.LastSeenHead = head
	}
	unstick := func(t store.Track) {
		if t == store.TrackReview {
			d.ClearThreads = true
		}
		st.SetStuck(t, "", "")
		d.Unstuck = append(d.Unstuck, t)
	}
	for _, t := range store.Tracks {
		if st.Stuck(t) != "" && in.Perm.CanLabel() && !pr.HasLabel(StuckLabel(pol.Labels, t)) {
			st.SetStuck(t, "", "") // a human removed the label: try again
			if t == store.TrackReview {
				d.ClearThreads = true
			}
		}
	}
	if isStuck(in, st, store.TrackReview, nil) && in.Perm.CanLabel() && answeredThread(in) {
		unstick(store.TrackReview) // a maintainer answered a thread the bot was waiting on
	}
	if isStuck(in, st, store.TrackConflicts, nil) && pr.Mergeable == model.MergeableOK {
		unstick(store.TrackConflicts) // the conflict is gone
	}
	if isStuck(in, st, store.TrackCI, nil) && len(failed)+len(pendingChecks)+len(missing) == 0 && len(pr.Checks) > 0 && !ciHeld(in) {
		unstick(store.TrackCI) // checks are green again
	}
	d.State = st
	stuckOn := func(t store.Track) bool { return isStuck(in, st, t, d.Unstuck) }

	if in.Running != "" {
		d.Action, d.Reason = ActWait, in.Running+" task running"
		return d
	}

	canPush := canPushPR(in)
	stuck := func(t store.Track, reason string) Decision {
		if in.Held != "" { // what it waits for may well change this
			d.Action, d.Reason = ActWait, in.Held
			return d
		}
		d.Action, d.Reason, d.StuckTrack = ActMarkStuck, reason, t
		d.State.SetStuck(t, reason, head)
		return d
	}
	wait := func(reason string) Decision {
		d.Action, d.Reason = ActWait, reason
		return d
	}
	var stuckWork []string // tracks with work left that are stuck

	// 1. Merge conflicts, proactively.
	if pr.Mergeable == model.Conflicting && pol.Conflicts.Proactive {
		switch {
		case stuckOn(store.TrackConflicts):
			stuckWork = append(stuckWork, "conflicts")
		case !canPush:
			return wait("merge conflict with " + pr.BaseRef + "; bot cannot push to this PR")
		case st.ConflictAttempts >= pol.Limits.MaxConflictAttempts:
			return stuck(store.TrackConflicts, fmt.Sprintf("merge conflict with %s persists after %d attempt(s)", pr.BaseRef, st.ConflictAttempts))
		default:
			d.Action, d.Reason = ActResolveConflicts, "merge conflict with "+pr.BaseRef
			return d
		}
	}

	// 2–3. Review: unreviewed commits, then review threads.
	pending, blocked := classifyThreads(in)
	if stuckOn(store.TrackReview) {
		stuckWork = append(stuckWork, "review")
	} else {
		if head != st.LastReviewedSHA {
			d.Action = ActReview
			if st.LastReviewedSHA == "" || pol.Review.Mode == "full" {
				d.Reason = "head " + short(head) + " not reviewed"
			} else {
				d.Reason = "new commits since " + short(st.LastReviewedSHA)
			}
			return d
		}
		if len(pending) > 0 {
			switch {
			case !canPush:
				return wait(fmt.Sprintf("%d unresolved thread(s); bot cannot push to this PR", len(pending)))
			case pol.Limits.MaxRounds > 0 && st.Rounds >= pol.Limits.MaxRounds:
				return stuck(store.TrackReview, fmt.Sprintf("%d unresolved thread(s) after %d fix round(s) (limits.max_rounds)", len(pending), st.Rounds))
			}
			d.Action, d.Threads = ActFixReview, pending
			d.Reason = fmt.Sprintf("%d unresolved thread(s)", len(pending))
			return d
		}
		if len(blocked) > 0 {
			return stuck(store.TrackReview, fmt.Sprintf("%d unresolved thread(s) the bot declined or flagged for a human", len(blocked)))
		}
	}

	// 3b. CI was held back ([skip ci]) while codebot reviewed; if the reviews
	// are done, start it on the final code. A stuck review keeps it held.
	if ciHeld(in) {
		if stuckOn(store.TrackReview) {
			d.Action, d.Reason = ActStuck, "stuck on "+strings.Join(stuckWork, ", ")+"; CI held until the review is done"
			return d
		}
		if !canPush && !CIWaiting(pr, pol.CI) {
			return wait("CI held back by codebot's [skip ci] commit; bot cannot push to this PR")
		}
		d.Action, d.Reason = ActRunCI, "reviews finished; run the CI that was held back during review"
		return d
	}

	// 4. CI.
	if len(failed) > 0 {
		sig := ciSignature(failed)
		names := sig
		switch {
		case stuckOn(store.TrackCI):
			stuckWork = append(stuckWork, "CI")
		case !pol.CI.FixFailures:
			return wait("failing checks: " + names + " (ci.fix_failures is off)")
		case !canPush:
			return wait("failing checks: " + names + "; bot cannot push to this PR")
		case pol.Limits.StuckOnRepeatedCISignature && st.LastCISignature == sig:
			return stuck(store.TrackCI, "same checks still failing after a fix attempt: "+names)
		case st.CIAttempts >= pol.Limits.MaxCIAttempts:
			return stuck(store.TrackCI, fmt.Sprintf("checks still failing after %d fix attempt(s): %s", st.CIAttempts, names))
		default:
			d.Action, d.FailedChecks, d.CISignature = ActFixCI, failed, sig
			d.Reason = "failing checks: " + names
			return d
		}
	}
	if len(stuckWork) > 0 {
		d.Action, d.Reason = ActStuck, "stuck on "+strings.Join(stuckWork, ", ")
		return d
	}
	if len(missing) > 0 || len(pendingChecks) > 0 {
		// Only CI is left if nothing after this step would block approval.
		d.WaitingForCI = !anyStuck(in, st, d.Unstuck) && !pr.ThreadsTruncated && pr.Mergeable != model.Conflicting
		if len(missing) > 0 {
			return wait("required checks not reported: " + strings.Join(missing, ", "))
		}
		return wait(fmt.Sprintf("%d check(s) pending", len(pendingChecks)))
	}

	// 5. Anything else that stops approval.
	switch {
	case anyStuck(in, st, d.Unstuck):
		return wait("a stuck label is on")
	case pr.ThreadsTruncated:
		return wait("more than 100 review threads; not supported yet")
	case pr.Mergeable == model.Conflicting:
		return wait("merge conflict (conflicts.proactive is off)")
	case pr.Mergeable != model.MergeableOK:
		return wait("GitHub is still computing mergeability")
	}

	// 6. All clear.
	if st.ApprovedSHA == head && pr.HasLabel(pol.Labels.Approved) {
		d.Action, d.Reason = ActDone, "approved at "+short(head)
		return d
	}
	d.Action, d.Reason = ActApprove, "reviewed, threads resolved, checks green"
	d.State.ApprovedSHA = head
	return d
}

func anyStuck(in Input, st store.PRState, unstuck []store.Track) bool {
	for _, t := range store.Tracks {
		if isStuck(in, st, t, unstuck) {
			return true
		}
	}
	return false
}

func resetBudget(st store.PRState) store.PRState {
	for _, t := range store.Tracks {
		st.SetStuck(t, "", "")
	}
	return st
}

// Trusted reports whether codebot may show a PR's content to codex at all:
// not PRs from forks outside the allowlist or by ignored authors.
func Trusted(pr model.PR, s config.Scope) bool {
	return (!pr.IsCrossRepo || containsFold(s.ForkOwnerAllowlist, pr.HeadOwner)) && !containsFold(s.IgnoreAuthors, pr.Author)
}

func ineligible(in Input) string {
	pr, s := in.PR, in.Policy.Scope
	switch {
	case pr.Head.OID == "":
		return "no head commit"
	case pr.IsDraft && !s.ProcessDrafts:
		return "draft"
	case pr.IsCrossRepo && !containsFold(s.ForkOwnerAllowlist, pr.HeadOwner):
		return "fork owner " + pr.HeadOwner + " not in allowlist"
	case containsFold(s.IgnoreAuthors, pr.Author):
		return "author " + pr.Author + " ignored"
	case len(s.BaseBranches) > 0 && !slices.Contains(s.BaseBranches, pr.BaseRef):
		return "base branch " + pr.BaseRef + " not in scope"
	}
	for _, l := range s.SkipLabels {
		if pr.HasLabel(l) {
			return "skip label " + l
		}
	}
	return ""
}

// canPushPR reports whether the bot can push to the PR's head branch.
func canPushPR(in Input) bool {
	pr := in.PR
	if !pr.IsCrossRepo {
		return in.Perm.CanPush()
	}
	if strings.EqualFold(pr.HeadOwner, in.BotUser) {
		return true // the bot's own fork
	}
	return pr.MaintainerCanModify && in.Perm.CanPush()
}

// SkipCIMarker in a commit message stops GitHub Actions from running push
// and pull_request workflows for that commit.
const SkipCIMarker = "[skip ci]"

// CIWaiting reports whether a workflow on the PR head waits for codebot's
// approval (ci.approval_environment), whoever pushed.
func CIWaiting(pr model.PR, ci config.CI) bool {
	return ci.ApprovalEnvironment != "" && slices.ContainsFunc(pr.Checks, func(c model.Check) bool {
		return c.State == model.CheckPending && c.Conclusion == "WAITING"
	})
}

// ciHeld reports whether CI on the PR head is held back until the reviews are
// done: it waits for approval, or the head is a codebot commit that skipped
// CI. A human's [skip ci] is left alone. With an approval gate, skipped heads
// count even if skip_during_review is off, since they may predate the gate.
func ciHeld(in Input) bool {
	h, ci := in.PR.Head, in.Policy.CI
	return CIWaiting(in.PR, ci) || (ci.SkipDuringReview || ci.ApprovalEnvironment != "") &&
		h.HasTrailer(in.Policy.Commit.Trailer) && strings.Contains(h.Message, SkipCIMarker)
}

// maintainerReplied reports whether a thread's last comment is a reply from
// someone whose comments the bot acts on (not the bot itself). Replies from
// anyone else don't reopen a thread.
func maintainerReplied(in Input, t model.Thread) bool {
	if len(t.Comments) < 2 {
		return false
	}
	last := t.Comments[len(t.Comments)-1]
	return !strings.EqualFold(last.Author, in.BotUser) &&
		slices.Contains(in.Policy.Comments.ActOnAuthorAssociations, last.Association)
}

// answeredThread reports whether a maintainer has answered a thread the bot
// declined or flagged for a human: by replying to it, or by resolving it
// (accepting the code as is).
func answeredThread(in Input) bool {
	for _, t := range in.PR.Threads {
		rec, ok := in.Threads[t.ID]
		if !ok || (rec.Status != store.ThreadDeclined && rec.Status != store.ThreadNeedsHuman) {
			continue
		}
		if t.IsResolved || (in.Policy.Comments.ReplyToThreads && maintainerReplied(in, t)) {
			return true
		}
	}
	return false
}

// classifyThreads splits unresolved actionable threads into those the bot
// should work on now (pending) and those it has already given up on (blocked).
func classifyThreads(in Input) (pending, blocked []model.Thread) {
	c := in.Policy.Comments
	// Findings posted before round markers existed: those from the PR's
	// earliest codebot review are round 1, later ones round 2+.
	var firstReview int64
	for _, t := range in.PR.Threads {
		f := t.First()
		if strings.EqualFold(f.Author, in.BotUser) && FindingSeverity(f.Body) != "" && f.ReviewID > 0 &&
			(firstReview == 0 || f.ReviewID < firstReview) {
			firstReview = f.ReviewID
		}
	}
	for _, t := range in.PR.Threads {
		if t.IsResolved {
			continue
		}
		first := t.First()
		if strings.EqualFold(first.Author, in.BotUser) {
			if !c.ActOnBotFindings {
				continue
			}
			if sev := FindingSeverity(first.Body); sev != "" {
				round := FindingRound(first.Body)
				if round == 0 && first.ReviewID > 0 && first.ReviewID != firstReview {
					round = 2
				}
				if !in.Policy.Review.Blocks(sev, round) {
					continue // advisory
				}
			}
		} else if !slices.Contains(c.ActOnAuthorAssociations, first.Association) {
			continue
		}

		rec, ok := in.Threads[t.ID]
		if ok && c.ReplyToThreads && maintainerReplied(in, t) {
			ok = false // a maintainer replied after the bot: look again
		}
		switch {
		case !ok:
			pending = append(pending, t)
		case rec.Status == store.ThreadFixed && !c.ResolveFixedThreads:
			// fixed and intentionally left open for the reviewer
		case rec.Status == store.ThreadFixed:
			pending = append(pending, t) // fixed but resolve failed or reopened
		default:
			blocked = append(blocked, t)
		}
	}
	return pending, blocked
}

// evalChecks applies ci.ignore_checks / ci.required_checks.
func evalChecks(checks []model.Check, ci config.CI) (failed, pending []model.Check, missing []string) {
	ignore := compileAll(ci.IgnoreChecks)
	required := compileAll(ci.RequiredChecks)
	matched := make([]bool, len(required))
	for _, ch := range checks {
		if matchAny(ignore, ch.Name) {
			continue
		}
		if len(required) > 0 {
			hit := false
			for i, re := range required {
				if re.MatchString(ch.Name) {
					matched[i], hit = true, true
				}
			}
			if !hit {
				continue
			}
		}
		switch ch.State {
		case model.CheckFailure:
			failed = append(failed, ch)
		case model.CheckPending:
			pending = append(pending, ch)
		}
	}
	for i, ok := range matched {
		if !ok {
			missing = append(missing, ci.RequiredChecks[i])
		}
	}
	return failed, pending, missing
}

func ciSignature(failed []model.Check) string {
	names := make([]string, len(failed))
	for i, c := range failed {
		names[i] = c.Name
	}
	sort.Strings(names)
	return strings.Join(slices.Compact(names), ", ")
}

// PlanLabels diffs the PR's labels against what the decision implies.
//
// Progress labels (reviewing/fixing) are on while that task runs *or* is the
// PR's next action (queued, or waiting for the next pass), so a PR the bot is
// about to work on is never unlabelled. The waiting-for-CI label is on when
// pending checks are all that stand between the PR and approval. Optional
// labels with an empty name are never touched.
func PlanLabels(in Input, d Decision) LabelPlan {
	if !in.Perm.CanLabel() || d.Action == ActSkip {
		return LabelPlan{}
	}
	l := in.Policy.Labels
	next := in.Running
	if next == "" && d.Action.IsTask() {
		next = string(d.Action)
	}
	trackStuck := map[store.Track]bool{}
	for _, t := range store.Tracks {
		trackStuck[t] = isStuck(in, d.State, t, d.Unstuck)
	}
	want := map[string]bool{
		l.Reviewing:            next == config.TaskReview,
		l.Fixing:               next != "" && next != config.TaskReview,
		l.Approved:             d.Action == ActApprove || d.Action == ActDone,
		l.ChangesRequested:     hasOutstanding(in, trackStuck),
		l.WaitingForCI:         d.WaitingForCI,
		l.WaitingForDependency: in.Dependency && in.Running == "",
		l.StuckReview:          trackStuck[store.TrackReview],
		l.StuckCI:              trackStuck[store.TrackCI],
		l.StuckConflicts:       trackStuck[store.TrackConflicts],
	}
	var p LabelPlan
	for _, name := range []string{l.ChangesRequested, l.WaitingForCI, l.WaitingForDependency, l.Reviewing, l.Fixing, l.Approved,
		l.StuckReview, l.StuckCI, l.StuckConflicts} {
		if name == "" {
			continue
		}
		has := in.PR.HasLabel(name)
		if want[name] && !has {
			p.Add = append(p.Add, name)
		} else if !want[name] && has {
			p.Remove = append(p.Remove, name)
		}
	}
	return p
}

// hasOutstanding reports whether the PR has known work left on a track that
// isn't stuck: unresolved actionable threads, failing checks, or a merge conflict. It ignores the
// action order, so the label stays put while e.g. a new commit is reviewed.
func hasOutstanding(in Input, stuck map[store.Track]bool) bool {
	if in.PR.Mergeable == model.Conflicting && !stuck[store.TrackConflicts] {
		return true
	}
	pending, blocked := classifyThreads(in)
	if len(pending)+len(blocked) > 0 && !stuck[store.TrackReview] {
		return true
	}
	failed, _, _ := evalChecks(in.PR.Checks, in.Policy.CI)
	return len(failed) > 0 && !stuck[store.TrackCI]
}

func compileAll(res []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(res))
	for _, r := range res {
		out = append(out, regexp.MustCompile(r)) // validated at config load
	}
	return out
}

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
