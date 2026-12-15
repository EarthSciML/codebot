package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"

	"github.com/ctessum/codebot/internal/model"
)

// snapshotQuery fetches everything the reconciler needs about a repo's open
// PRs in one paginated query.
const snapshotQuery = `
query($owner: String!, $name: String!, $cursor: String) {
  rateLimit { remaining resetAt cost }
  repository(owner: $owner, name: $name) {
    viewerPermission
    pullRequests(states: OPEN, first: 20, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url isDraft isCrossRepository maintainerCanModify mergeable
        author { login }
        headRefName baseRefName
        headRepositoryOwner { login }
        headRepository { nameWithOwner }
        baseRef { target { oid } }
        labels(first: 50) { nodes { name } }
        reviewThreads(first: 100) {
          pageInfo { hasNextPage }
          nodes {
            id isResolved isOutdated path line
            comments(first: 30) { nodes { author { login } authorAssociation body url pullRequestReview { databaseId } } }
          }
        }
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

type rawLogin struct {
	Login string `json:"login"`
}

type rawPR struct {
	Number              int       `json:"number"`
	Title               string    `json:"title"`
	URL                 string    `json:"url"`
	IsDraft             bool      `json:"isDraft"`
	IsCrossRepository   bool      `json:"isCrossRepository"`
	MaintainerCanModify bool      `json:"maintainerCanModify"`
	Mergeable           string    `json:"mergeable"`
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
	ReviewThreads struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []struct {
			ID         string `json:"id"`
			IsResolved bool   `json:"isResolved"`
			IsOutdated bool   `json:"isOutdated"`
			Path       string `json:"path"`
			Line       *int   `json:"line"`
			Comments   struct {
				Nodes []struct {
					Author            *rawLogin `json:"author"`
					AuthorAssociation string    `json:"authorAssociation"`
					Body              string    `json:"body"`
					URL               string    `json:"url"`
					Review            *struct {
						DatabaseID int64 `json:"databaseId"`
					} `json:"pullRequestReview"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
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

// RateLimit is the GraphQL rate-limit state after the last snapshot.
type RateLimit struct {
	Remaining int
	ResetAt   string
}

// Snapshot fetches the bot's permission and all open PRs of a repo.
func (c *Client) Snapshot(ctx context.Context, owner, name string) (model.Repo, RateLimit, error) {
	repo := model.Repo{Owner: owner, Name: name}
	var rl RateLimit
	var cursor *string
	for page := 0; page < 50; page++ {
		var raw rawSnapshot
		vars := map[string]any{"owner": owner, "name": name, "cursor": cursor}
		if err := c.GraphQL(ctx, snapshotQuery, vars, &raw); err != nil {
			return repo, rl, fmt.Errorf("%s/%s: %w", owner, name, err)
		}
		if raw.Repository == nil {
			return repo, rl, fmt.Errorf("%s/%s: repository not found or not visible", owner, name)
		}
		rl = RateLimit{Remaining: raw.RateLimit.Remaining, ResetAt: raw.RateLimit.ResetAt}
		repo.Permission = model.Permission(raw.Repository.ViewerPermission)
		for _, rp := range raw.Repository.PullRequests.Nodes {
			repo.PRs = append(repo.PRs, normalizePR(owner+"/"+name, rp))
		}
		pi := raw.Repository.PullRequests.PageInfo
		if !pi.HasNextPage {
			break
		}
		cursor = &pi.EndCursor
	}
	return repo, rl, nil
}

// ParseSnapshotPage normalizes one raw GraphQL `data` payload (used by tests).
func ParseSnapshotPage(fullName string, data []byte) (model.Permission, []model.PR, error) {
	var raw rawSnapshot
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", nil, err
	}
	if raw.Repository == nil {
		return "", nil, fmt.Errorf("no repository in payload")
	}
	var prs []model.PR
	for _, rp := range raw.Repository.PullRequests.Nodes {
		prs = append(prs, normalizePR(fullName, rp))
	}
	return model.Permission(raw.Repository.ViewerPermission), prs, nil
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
		URL:                 rp.URL,
		Author:              login(rp.Author),
		IsDraft:             rp.IsDraft,
		IsCrossRepo:         rp.IsCrossRepository,
		HeadOwner:           login(rp.HeadRepositoryOwner),
		HeadRef:             rp.HeadRefName,
		BaseRef:             rp.BaseRefName,
		Mergeable:           model.Mergeable(rp.Mergeable),
		MaintainerCanModify: rp.MaintainerCanModify,
		ThreadsTruncated:    rp.ReviewThreads.PageInfo.HasNextPage,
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
	for _, t := range rp.ReviewThreads.Nodes {
		th := model.Thread{ID: t.ID, IsResolved: t.IsResolved, IsOutdated: t.IsOutdated, Path: t.Path}
		if t.Line != nil {
			th.Line = *t.Line
		}
		for _, c := range t.Comments.Nodes {
			mc := model.Comment{Author: login(c.Author), Association: c.AuthorAssociation, Body: c.Body, URL: c.URL}
			if c.Review != nil {
				mc.ReviewID = c.Review.DatabaseID
			}
			th.Comments = append(th.Comments, mc)
		}
		pr.Threads = append(pr.Threads, th)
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
