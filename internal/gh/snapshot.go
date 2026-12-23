package gh

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ctessum/codebot/internal/model"
)

// snapshotQuery lists a repo's open PRs with everything the reconciler needs
// except review threads. It is cheap (1 point a page): GitHub prices a query by
// how many nested lists it fetches, and the threads×comments lists are what
// made the old all-in-one query cost 21 points.
const snapshotQuery = `
query($owner: String!, $name: String!, $cursor: String) {
  rateLimit { remaining resetAt cost }
  repository(owner: $owner, name: $name) {
    viewerPermission
    pullRequests(states: OPEN, first: 20, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title body url isDraft isCrossRepository maintainerCanModify mergeable updatedAt
        author { login }
        headRefName baseRefName
        headRepositoryOwner { login }
        headRepository { nameWithOwner }
        baseRef { target { oid } }
        labels(first: 50) { nodes { name } }
        commits(last: 1) {
          nodes { commit {
            oid message
            author { user { login } }
            statusCheckRollup {
              contexts(first: 100) {
                nodes {
                  __typename
                  ... on CheckRun {
                    databaseId name status conclusion detailsUrl startedAt
                    checkSuite { workflowRun { databaseId } }
                  }
                  ... on StatusContext { context state targetUrl createdAt }
                }
              }
            }
          } }
        }
      }
    }
  }
}`

// threadsQuery fetches one PR's review threads (2 points). Each thread gets
// its opening comment and its latest threadTailComments comments, which is
// all codebot reads: the finding, and the replies that follow it.
const threadsQuery = `
query($owner: String!, $name: String!, $number: Int!) {
  rateLimit { remaining resetAt cost }
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100) {
        pageInfo { hasNextPage }
        nodes {
          id isResolved isOutdated path line
          head: comments(first: 1) { nodes { ...c } }
          tail: comments(last: 20) { totalCount nodes { ...c } }
        }
      }
    }
  }
}
fragment c on PullRequestReviewComment { author { login } authorAssociation body url pullRequestReview { databaseId } }`

// threadTailComments must match the comments(last: N) in threadsQuery.
const threadTailComments = 20

type rawComment struct {
	Author            *rawLogin `json:"author"`
	AuthorAssociation string    `json:"authorAssociation"`
	Body              string    `json:"body"`
	URL               string    `json:"url"`
	Review            *struct {
		DatabaseID int64 `json:"databaseId"`
	} `json:"pullRequestReview"`
}

type rawThreads struct {
	PageInfo struct {
		HasNextPage bool `json:"hasNextPage"`
	} `json:"pageInfo"`
	Nodes []struct {
		ID         string `json:"id"`
		IsResolved bool   `json:"isResolved"`
		IsOutdated bool   `json:"isOutdated"`
		Path       string `json:"path"`
		Line       *int   `json:"line"`
		Head       struct {
			Nodes []rawComment `json:"nodes"`
		} `json:"head"`
		Tail struct {
			TotalCount int          `json:"totalCount"`
			Nodes      []rawComment `json:"nodes"`
		} `json:"tail"`
	} `json:"nodes"`
}

type rawLogin struct {
	Login string `json:"login"`
}

type rawPR struct {
	Number              int       `json:"number"`
	Title               string    `json:"title"`
	Body                string    `json:"body"`
	URL                 string    `json:"url"`
	IsDraft             bool      `json:"isDraft"`
	IsCrossRepository   bool      `json:"isCrossRepository"`
	MaintainerCanModify bool      `json:"maintainerCanModify"`
	Mergeable           string    `json:"mergeable"`
	UpdatedAt           string    `json:"updatedAt"`
	Author              *rawLogin `json:"author"`
	HeadRefName         string    `json:"headRefName"`
	BaseRefName         string    `json:"baseRefName"`
	HeadRepositoryOwner *rawLogin `json:"headRepositoryOwner"`
	HeadRepository      *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"headRepository"`
	BaseRef *struct {
		Target struct {
			OID string `json:"oid"`
		} `json:"target"`
	} `json:"baseRef"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				OID     string `json:"oid"`
				Message string `json:"message"`
				Author  *struct {
					User *rawLogin `json:"user"`
				} `json:"author"`
				StatusCheckRollup *struct {
					Contexts struct {
						Nodes []rawContext `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type rawContext struct {
	Typename string `json:"__typename"`
	// CheckRun
	DatabaseID int64   `json:"databaseId"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
	DetailsURL string  `json:"detailsUrl"`
	StartedAt  string  `json:"startedAt"`
	CheckSuite *struct {
		WorkflowRun *struct {
			DatabaseID int64 `json:"databaseId"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
	// StatusContext
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"targetUrl"`
	CreatedAt string `json:"createdAt"`
}

type rawSnapshot struct {
	RateLimit struct {
		Remaining int    `json:"remaining"`
		ResetAt   string `json:"resetAt"`
		Cost      int    `json:"cost"`
	} `json:"rateLimit"`
	Repository *struct {
		ViewerPermission string `json:"viewerPermission"`
		PullRequests     struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []rawPR `json:"nodes"`
		} `json:"pullRequests"`
	} `json:"repository"`
}

// RateLimit is the GraphQL rate-limit state after a snapshot.
type RateLimit struct {
	Remaining int    // points left in the current window
	ResetAt   string // RFC 3339 time the window resets
	Cost      int    // points this snapshot used
}

func (rl *RateLimit) add(remaining int, resetAt string, cost int) {
	rl.Remaining, rl.ResetAt, rl.Cost = remaining, resetAt, rl.Cost+cost
}

// DefaultThreadMaxAge is how long cached review threads of an unchanged PR
// are reused before they are fetched again.
const DefaultThreadMaxAge = 10 * time.Minute

// threadEntry caches one PR's review threads.
type threadEntry struct {
	updatedAt string // the PR's updatedAt when the threads were fetched
	fetched   time.Time
	threads   []model.Thread
	truncated bool
}

// fresh reports whether e can stand in for a fetch of a PR last updated at
// updatedAt. A new comment or review bumps the PR's updatedAt; resolving a
// thread may not, so entries also expire after maxAge.
func (e *threadEntry) fresh(updatedAt string, now time.Time, maxAge time.Duration) bool {
	return e != nil && e.updatedAt == updatedAt && updatedAt != "" && now.Sub(e.fetched) < maxAge
}

// ForgetThreads drops a PR's cached review threads, so the next snapshot
// fetches them. Call it after codebot changes a PR.
func (c *Client) ForgetThreads(fullName string, number int) {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	delete(c.threads, fmt.Sprintf("%s#%d", fullName, number))
}

// Snapshot fetches the bot's permission and all open PRs of a repo. Review
// threads come from a cache unless the PR changed or the cache is older than
// ThreadMaxAge.
func (c *Client) Snapshot(ctx context.Context, owner, name string) (model.Repo, RateLimit, error) {
	fullName := owner + "/" + name
	repo := model.Repo{Owner: owner, Name: name}
	var rl RateLimit
	var cursor *string
	updated := map[int]string{}
	for page := 0; page < 50; page++ {
		var raw rawSnapshot
		vars := map[string]any{"owner": owner, "name": name, "cursor": cursor}
		if err := c.GraphQL(ctx, snapshotQuery, vars, &raw); err != nil {
			return repo, rl, fmt.Errorf("%s: %w", fullName, err)
		}
		if raw.Repository == nil {
			return repo, rl, fmt.Errorf("%s: repository not found or not visible", fullName)
		}
		rl.add(raw.RateLimit.Remaining, raw.RateLimit.ResetAt, raw.RateLimit.Cost)
		repo.Permission = model.Permission(raw.Repository.ViewerPermission)
		for _, rp := range raw.Repository.PullRequests.Nodes {
			repo.PRs = append(repo.PRs, normalizePR(fullName, rp))
			updated[rp.Number] = rp.UpdatedAt
		}
		pi := raw.Repository.PullRequests.PageInfo
		if !pi.HasNextPage {
			break
		}
		cursor = &pi.EndCursor
	}

	maxAge := c.ThreadMaxAge
	if maxAge <= 0 {
		maxAge = DefaultThreadMaxAge
	}
	open := map[string]bool{}
	for i := range repo.PRs {
		pr := &repo.PRs[i]
		k := fmt.Sprintf("%s#%d", fullName, pr.Number)
		open[k] = true
		c.threadMu.Lock()
		e := c.threads[k]
		c.threadMu.Unlock()
		if !e.fresh(updated[pr.Number], time.Now(), maxAge) {
			fetched := time.Now()
			var raw struct {
				RateLimit struct {
					Remaining int    `json:"remaining"`
					ResetAt   string `json:"resetAt"`
					Cost      int    `json:"cost"`
				} `json:"rateLimit"`
				Repository *struct {
					PullRequest *struct {
						ReviewThreads rawThreads `json:"reviewThreads"`
					} `json:"pullRequest"`
				} `json:"repository"`
			}
			vars := map[string]any{"owner": owner, "name": name, "number": pr.Number}
			if err := c.GraphQL(ctx, threadsQuery, vars, &raw); err != nil {
				return repo, rl, fmt.Errorf("%s#%d threads: %w", fullName, pr.Number, err)
			}
			if raw.Repository == nil || raw.Repository.PullRequest == nil {
				return repo, rl, fmt.Errorf("%s#%d threads: pull request not found", fullName, pr.Number)
			}
			rl.add(raw.RateLimit.Remaining, raw.RateLimit.ResetAt, raw.RateLimit.Cost)
			threads, truncated := normalizeThreads(raw.Repository.PullRequest.ReviewThreads)
			e = &threadEntry{updatedAt: updated[pr.Number], fetched: fetched, threads: threads, truncated: truncated}
			c.threadMu.Lock()
			c.threads[k] = e
			c.threadMu.Unlock()
		}
		pr.Threads, pr.ThreadsTruncated = e.threads, e.truncated
	}
	// Forget PRs that are no longer open.
	c.threadMu.Lock()
	for k := range c.threads {
		if strings.HasPrefix(k, fullName+"#") && !open[k] {
			delete(c.threads, k)
		}
	}
	c.threadMu.Unlock()
	return repo, rl, nil
}

// normalizeThreads converts a threadsQuery result. A thread with more
// comments than the tail holds gets its opening comment followed by the
// latest threadTailComments; the ones between are left out.
func normalizeThreads(rt rawThreads) ([]model.Thread, bool) {
	var out []model.Thread
	for _, t := range rt.Nodes {
		th := model.Thread{ID: t.ID, IsResolved: t.IsResolved, IsOutdated: t.IsOutdated, Path: t.Path}
		if t.Line != nil {
			th.Line = *t.Line
		}
		var raws []rawComment
		if t.Tail.TotalCount > len(t.Tail.Nodes) && len(t.Head.Nodes) > 0 {
			raws = append(raws, t.Head.Nodes[0])
		}
		raws = append(raws, t.Tail.Nodes...)
		if len(raws) == 0 {
			raws = t.Head.Nodes
		}
		for _, c := range raws {
			mc := model.Comment{Author: login(c.Author), Association: c.AuthorAssociation, Body: c.Body, URL: c.URL}
			if c.Review != nil {
				mc.ReviewID = c.Review.DatabaseID
			}
			th.Comments = append(th.Comments, mc)
		}
		out = append(out, th)
	}
	return out, rt.PageInfo.HasNextPage
}

func login(l *rawLogin) string {
	if l == nil {
		return ""
	}
	return l.Login
}

func normalizePR(fullName string, rp rawPR) model.PR {
	pr := model.PR{
		Repo:                fullName,
		Number:              rp.Number,
		Title:               rp.Title,
		Body:                rp.Body,
		URL:                 rp.URL,
		Author:              login(rp.Author),
		IsDraft:             rp.IsDraft,
		IsCrossRepo:         rp.IsCrossRepository,
		HeadOwner:           login(rp.HeadRepositoryOwner),
		HeadRef:             rp.HeadRefName,
		BaseRef:             rp.BaseRefName,
		Mergeable:           model.Mergeable(rp.Mergeable),
		MaintainerCanModify: rp.MaintainerCanModify,
	}
	if rp.HeadRepository != nil {
		pr.HeadRepo = rp.HeadRepository.NameWithOwner
	}
	if rp.BaseRef != nil {
		pr.BaseTip = rp.BaseRef.Target.OID
	}
	for _, l := range rp.Labels.Nodes {
		pr.Labels = append(pr.Labels, l.Name)
	}
	if len(rp.Commits.Nodes) > 0 {
		c := rp.Commits.Nodes[0].Commit
		pr.Head = model.Commit{OID: c.OID, Message: c.Message}
		if c.Author != nil {
			pr.Head.Author = login(c.Author.User)
		}
		if c.StatusCheckRollup != nil {
			pr.Checks = normalizeChecks(c.StatusCheckRollup.Contexts.Nodes)
		}
	}
	return pr
}

var actionsRunURL = regexp.MustCompile(`/actions/runs/(\d+)`)

// normalizeChecks maps check runs and commit statuses to model.Check, keeping
// only the most recent entry per name (re-runs create duplicates).
func normalizeChecks(ctxs []rawContext) []model.Check {
	type entry struct {
		check model.Check
		when  string
	}
	latest := map[string]entry{}
	var order []string
	for _, c := range ctxs {
		var ch model.Check
		var when string
		switch c.Typename {
		case "CheckRun":
			ch = model.Check{ID: c.DatabaseID, Name: c.Name, DetailsURL: c.DetailsURL}
			when = c.StartedAt
			if when == "" {
				when = "~" // queued (e.g. a re-run): newer than any timestamp
			}
			concl := ""
			if c.Conclusion != nil {
				concl = *c.Conclusion
			}
			if c.Status != "COMPLETED" {
				ch.State, ch.Conclusion = model.CheckPending, c.Status
			} else {
				ch.Conclusion = concl
				switch concl {
				case "SUCCESS":
					ch.State = model.CheckSuccess
				case "NEUTRAL", "SKIPPED":
					ch.State = model.CheckNeutral
				case "STALE":
					ch.State = model.CheckPending
				default: // FAILURE, CANCELLED, TIMED_OUT, ACTION_REQUIRED, STARTUP_FAILURE
					ch.State = model.CheckFailure
				}
			}
			if c.CheckSuite != nil && c.CheckSuite.WorkflowRun != nil {
				ch.RunID = c.CheckSuite.WorkflowRun.DatabaseID
			} else if m := actionsRunURL.FindStringSubmatch(c.DetailsURL); m != nil {
				ch.RunID, _ = strconv.ParseInt(m[1], 10, 64)
			}
		case "StatusContext":
			ch = model.Check{Name: c.Context, DetailsURL: c.TargetURL, Conclusion: c.State}
			when = c.CreatedAt
			switch c.State {
			case "SUCCESS":
				ch.State = model.CheckSuccess
			case "PENDING", "EXPECTED":
				ch.State = model.CheckPending
			default: // FAILURE, ERROR
				ch.State = model.CheckFailure
			}
		default:
			continue
		}
		prev, ok := latest[ch.Name]
		if !ok {
			order = append(order, ch.Name)
		}
		if !ok || when >= prev.when {
			latest[ch.Name] = entry{ch, when}
		}
	}
	out := make([]model.Check, 0, len(order))
	for _, n := range order {
		out = append(out, latest[n].check)
	}
	return out
}
