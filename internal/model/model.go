// Package model holds the normalized, provider-independent view of a pull
// request that the reconciler reasons about. The gh package fills it in from
// the GitHub API; tests build it by hand.
package model

import "strings"

// Mergeable mirrors GitHub's MergeableState.
type Mergeable string

const (
	MergeableOK  Mergeable = "MERGEABLE"
	Conflicting  Mergeable = "CONFLICTING"
	MergeUnknown Mergeable = "UNKNOWN"
)

// CheckState is a normalized check / status result.
type CheckState string

const (
	CheckPending CheckState = "pending"
	CheckSuccess CheckState = "success"
	CheckFailure CheckState = "failure"
	CheckNeutral CheckState = "neutral" // neutral or skipped: does not block
)

// Check is one CI check run or commit status on the PR head.
type Check struct {
	ID         int64 // check run id (== Actions job id); 0 for commit statuses
	Name       string
	State      CheckState
	Conclusion string // raw provider conclusion/state, for logs
	DetailsURL string
	RunID      int64 // GitHub Actions workflow run id, 0 if not Actions
}

// Comment is one comment in a review thread.
type Comment struct {
	Author      string
	Association string // OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, NONE, ...
	Body        string
	URL         string
	ReviewID    int64 // database id of the review the comment belongs to (0 if none)
}

// Thread is a pull request review thread.
type Thread struct {
	ID         string
	IsResolved bool
	IsOutdated bool
	Path       string
	Line       int
	Comments   []Comment // oldest first; may be truncated
}

// First returns the thread's opening comment, or a zero Comment.
func (t Thread) First() Comment {
	if len(t.Comments) == 0 {
		return Comment{}
	}
	return t.Comments[0]
}

// Commit is the PR head commit.
type Commit struct {
	OID     string
	Message string
	Author  string // GitHub login, may be empty
}

// HasTrailer reports whether the commit message carries the given git trailer key.
func (c Commit) HasTrailer(key string) bool {
	if key == "" {
		return false
	}
	for _, line := range strings.Split(c.Message, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), key+":") {
			return true
		}
	}
	return false
}

// Permission is the bot's permission on a repository.
type Permission string

const (
	PermRead     Permission = "READ"
	PermTriage   Permission = "TRIAGE"
	PermWrite    Permission = "WRITE"
	PermMaintain Permission = "MAINTAIN"
	PermAdmin    Permission = "ADMIN"
)

func (p Permission) rank() int {
	switch p {
	case PermTriage:
		return 1
	case PermWrite:
		return 2
	case PermMaintain:
		return 3
	case PermAdmin:
		return 4
	}
	return 0
}

// CanLabel reports whether labels can be added/removed.
func (p Permission) CanLabel() bool { return p.rank() >= 1 }

// CanPush reports whether branches in the repo can be pushed to.
func (p Permission) CanPush() bool { return p.rank() >= 2 }

// Repo is a repository and the bot's access to it.
type Repo struct {
	Owner, Name string
	Permission  Permission
	PRs         []PR
}

// FullName returns owner/name.
func (r Repo) FullName() string { return r.Owner + "/" + r.Name }

// PR is a snapshot of an open pull request.
type PR struct {
	Repo                string // owner/name
	Number              int
	Title               string
	Body                string // description
	URL                 string
	Author              string
	IsDraft             bool
	IsCrossRepo         bool
	HeadOwner           string // owner of the head repository
	HeadRepo            string // owner/name of the head repository
	HeadRef             string
	BaseRef             string
	BaseTip             string // current tip of the base branch
	Head                Commit
	Mergeable           Mergeable
	MaintainerCanModify bool
	Labels              []string
	Threads             []Thread
	ThreadsTruncated    bool
	Checks              []Check
}

// HasLabel reports whether the PR carries the label (case-insensitive, as on GitHub).
func (p PR) HasLabel(name string) bool {
	for _, l := range p.Labels {
		if strings.EqualFold(l, name) {
			return true
		}
	}
	return false
}
