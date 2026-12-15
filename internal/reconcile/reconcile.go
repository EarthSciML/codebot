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
	ActStuck            Action = "stuck"  // already stuck; waiting for a human
	ActWait             Action = "wait"   // nothing to do until something changes
	ActDone             Action = "done"   // approved at this head; nothing to do
	ActReview           Action = "review" // run a review task
	ActFixReview        Action = "fix-review"
	ActFixCI            Action = "fix-ci"
	ActResolveConflicts Action = "resolve-conflicts"
	ActApprove          Action = "approve"    // add the approved label
	ActMarkStuck        Action = "mark-stuck" // add the stuck label + comment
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
	ClearThreads bool // forget thread records (human push / unstick)
	Unstuck      bool // a maintainer answered a thread the bot was waiting on: remove the stuck label
	WaitingForCI bool // only pending/missing checks stand between the PR and approval
	Labels       LabelPlan
}

// Decide computes the next action for a PR.
func Decide(in Input) Decision {
	d := decide(in)
	d.StateChanged = d.State != in.State
	d.Labels = PlanLabels(in, d)
	return d
}

func decide(in Input) Decision {
	pr, pol := in.PR, in.Policy
	st := in.State
	d := Decision{State: st}

	if why := ineligible(in); why != "" {
		return Decision{Action: ActSkip, Reason: why, State: st}
	}

	// --- bookkeeping: detect human pushes and manual unsticking ---
	head := pr.Head.OID
	if st.LastSeenHead != head {
		if st.LastSeenHead != "" && !pr.Head.HasTrailer(pol.Commit.Trailer) {
			// A human (or GitHub's "update branch") pushed: give the bot a fresh budget.
			st = resetBudget(st)
			d.ClearThreads = true
		}
		st.LastSeenHead = head
	}
	if st.StuckReason != "" && in.Perm.CanLabel() && !pr.HasLabel(pol.Labels.Stuck) {
		// A human removed the stuck label: try again.
		st = resetBudget(st)
		d.ClearThreads = true
	}
	if (st.StuckReason != "" || pr.HasLabel(pol.Labels.Stuck)) && in.Perm.CanLabel() && answeredThread(in) {
		// A maintainer replied to a thread the bot declined or asked them
		// about: act on the answer.
		st = resetBudget(st)
		d.ClearThreads, d.Unstuck = true, true
	}
	d.State = st

	if pr.HasLabel(pol.Labels.Stuck) && !d.Unstuck {
		d.Action, d.Reason = ActStuck, "stuck label present"
		if st.StuckReason != "" {
			d.Reason = "stuck: " + st.StuckReason
		}
		return d
	}
	if st.StuckReason != "" {
		d.Action, d.Reason = ActStuck, "stuck: "+st.StuckReason+" (push a commit to retry)"
		return d
	}
	if in.Running != "" {
		d.Action, d.Reason = ActWait, in.Running+" task running"
		return d
	}

	canPush := canPushPR(in)
	stuck := func(reason string) Decision {
		d.Action, d.Reason = ActMarkStuck, reason
		d.State.StuckReason, d.State.StuckHead = reason, head
		return d
	}
	wait := func(reason string) Decision {
		d.Action, d.Reason = ActWait, reason
		return d
	}

	// 1. Merge conflicts, proactively.
	if pr.Mergeable == model.Conflicting && pol.Conflicts.Proactive {
		switch {
		case !canPush:
			return wait("merge conflict with " + pr.BaseRef + "; bot cannot push to this PR")
		case st.ConflictAttempts >= pol.Limits.MaxConflictAttempts:
			return stuck(fmt.Sprintf("merge conflict with %s persists after %d attempt(s)", pr.BaseRef, st.ConflictAttempts))
		}
		d.Action, d.Reason = ActResolveConflicts, "merge conflict with "+pr.BaseRef
		return d
	}

	// 2. Unreviewed commits.
	if head != st.LastReviewedSHA {
		d.Action = ActReview
		if st.LastReviewedSHA == "" || pol.Review.Mode == "full" {
			d.Reason = "head " + short(head) + " not reviewed"
		} else {
			d.Reason = "new commits since " + short(st.LastReviewedSHA)
		}
		return d
	}

	// 3. Review threads.
	pending, blocked := classifyThreads(in)
	if len(pending) > 0 {
		switch {
		case !canPush:
			return wait(fmt.Sprintf("%d unresolved thread(s); bot cannot push to this PR", len(pending)))
		case st.Rounds >= pol.Limits.MaxRounds:
			return stuck(fmt.Sprintf("%d unresolved thread(s) after %d fix round(s)", len(pending), st.Rounds))
		}
		d.Action, d.Threads = ActFixReview, pending
		d.Reason = fmt.Sprintf("%d unresolved thread(s)", len(pending))
		return d
	}

	// 4. CI.
	failed, pendingChecks, missing := evalChecks(pr.Checks, pol.CI)
	if len(failed) > 0 {
		sig := ciSignature(failed)
		names := sig
		switch {
		case !pol.CI.FixFailures:
			return wait("failing checks: " + names + " (ci.fix_failures is off)")
		case !canPush:
			return wait("failing checks: " + names + "; bot cannot push to this PR")
		case pol.Limits.StuckOnRepeatedCISignature && st.LastCISignature == sig:
			return stuck("same checks still failing after a fix attempt: " + names)
		case st.CIAttempts >= pol.Limits.MaxCIAttempts:
			return stuck(fmt.Sprintf("checks still failing after %d fix attempt(s): %s", st.CIAttempts, names))
		}
		d.Action, d.FailedChecks, d.CISignature = ActFixCI, failed, sig
		d.Reason = "failing checks: " + names
		return d
	}
	if len(missing) > 0 || len(pendingChecks) > 0 {
		// Only CI is left if nothing after this step would block approval.
		d.WaitingForCI = len(blocked) == 0 && !pr.ThreadsTruncated && pr.Mergeable != model.Conflicting
		if len(missing) > 0 {
			return wait("required checks not reported: " + strings.Join(missing, ", "))
		}
		return wait(fmt.Sprintf("%d check(s) pending", len(pendingChecks)))
	}

	// 5. Threads the bot declined or flagged need a human.
	if len(blocked) > 0 {
		return stuck(fmt.Sprintf("%d unresolved thread(s) the bot declined or flagged for a human", len(blocked)))
	}

	// 6. Anything else that stops approval.
	switch {
	case pr.ThreadsTruncated:
		return wait("more than 100 review threads; not supported yet")
	case pr.Mergeable == model.Conflicting:
		return wait("merge conflict (conflicts.proactive is off)")
	case pr.Mergeable != model.MergeableOK:
		return wait("GitHub is still computing mergeability")
	}

	// 7. All clear.
	if st.ApprovedSHA == head && pr.HasLabel(pol.Labels.Approved) {
		d.Action, d.Reason = ActDone, "approved at "+short(head)
		return d
	}
	d.Action, d.Reason = ActApprove, "reviewed, threads resolved, checks green"
	d.State.ApprovedSHA = head
	return d
}

func resetBudget(st store.PRState) store.PRState {
	st.Rounds, st.CIAttempts, st.ConflictAttempts = 0, 0, 0
	st.LastCISignature, st.StuckReason, st.StuckHead = "", "", ""
	return st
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
	stuck := d.Action == ActStuck || d.Action == ActMarkStuck
	want := map[string]bool{
		l.Reviewing:        !stuck && next == config.TaskReview,
		l.Fixing:           !stuck && next != "" && next != config.TaskReview,
		l.Approved:         d.Action == ActApprove || d.Action == ActDone,
		l.ChangesRequested: !stuck && hasOutstanding(in),
		l.WaitingForCI:     d.WaitingForCI,
	}
	var p LabelPlan
	for _, name := range []string{l.ChangesRequested, l.WaitingForCI, l.Reviewing, l.Fixing, l.Approved} {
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
	if d.Action == ActMarkStuck && !in.PR.HasLabel(l.Stuck) {
		p.Add = append(p.Add, l.Stuck)
	}
	if d.Unstuck && !stuck && in.PR.HasLabel(l.Stuck) {
		p.Remove = append(p.Remove, l.Stuck)
	}
	return p
}

// hasOutstanding reports whether the PR has known work left: unresolved
// actionable threads, failing checks, or a merge conflict. It ignores the
// action order, so the label stays put while e.g. a new commit is reviewed.
func hasOutstanding(in Input) bool {
	if in.PR.Mergeable == model.Conflicting {
		return true
	}
	pending, blocked := classifyThreads(in)
	if len(pending)+len(blocked) > 0 {
		return true
	}
	failed, _, _ := evalChecks(in.PR.Checks, in.Policy.CI)
	return len(failed) > 0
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
