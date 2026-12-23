// Package store persists per-PR bookkeeping and task history in SQLite.
//
// GitHub is the source of truth for PR content, labels, threads and checks;
// the store only keeps what GitHub can't tell us: which SHA we last reviewed,
// loop-guard counters, how we handled each thread, and task history.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// PRState is codebot's memory about one PR.
type PRState struct {
	Repo             string
	Number           int
	LastSeenHead     string // head SHA at the previous reconcile
	LastReviewedSHA  string // head SHA the last review covered
	ApprovedSHA      string // head SHA the approved label was applied for
	Rounds           int    // fix-review tasks run since the last human push
	CIAttempts       int    // fix-ci tasks run since the last human push
	ConflictAttempts int    // resolve-conflicts tasks since the last human push
	LastCISignature  string // signature of the last CI failure we tried to fix
	// Stuck reasons, one per track; non-empty while that track is stuck.
	StuckReason          string // review track (reviews and review-thread fixes)
	StuckHead            string // head SHA when the review track became stuck
	StuckCIReason        string // CI-fix track
	StuckConflictsReason string // merge-conflict track
	UpdatedAt            time.Time
}

// Track is a kind of work codebot can be stuck on independently.
type Track string

const (
	TrackReview    Track = "review"
	TrackCI        Track = "ci"
	TrackConflicts Track = "conflicts"
)

// Tracks lists every track.
var Tracks = []Track{TrackReview, TrackCI, TrackConflicts}

// Stuck returns the stuck reason of a track ("" if not stuck).
func (st PRState) Stuck(t Track) string {
	switch t {
	case TrackCI:
		return st.StuckCIReason
	case TrackConflicts:
		return st.StuckConflictsReason
	}
	return st.StuckReason
}

// SetStuck sets (or, with "", clears) a track's stuck reason and resets
// that track's budget when clearing.
func (st *PRState) SetStuck(t Track, reason, head string) {
	switch t {
	case TrackCI:
		st.StuckCIReason = reason
		if reason == "" {
			st.CIAttempts, st.LastCISignature = 0, ""
		}
	case TrackConflicts:
		st.StuckConflictsReason = reason
		if reason == "" {
			st.ConflictAttempts = 0
		}
	default:
		st.StuckReason, st.StuckHead = reason, head
		if reason == "" {
			st.Rounds, st.StuckHead = 0, ""
		}
	}
}

// ThreadStatus is how codebot last handled a review thread.
type ThreadStatus string

const (
	ThreadFixed      ThreadStatus = "fixed"
	ThreadDeclined   ThreadStatus = "declined"
	ThreadNeedsHuman ThreadStatus = "needs_human"
	ThreadDeferred   ThreadStatus = "deferred" // moved to a follow-up issue at a maintainer's request
)

// ThreadRecord is codebot's note about one review thread.
type ThreadRecord struct {
	ThreadID string
	Status   ThreadStatus
	Note     string
	HeadSHA  string // PR head when this was recorded
}

// TaskStatus is the lifecycle state of a task.
type TaskStatus string

const (
	TaskRunning   TaskStatus = "running"
	TaskSucceeded TaskStatus = "succeeded"
	TaskFailed    TaskStatus = "failed"
	TaskAborted   TaskStatus = "aborted"
)

// Task is one codex run against a PR.
type Task struct {
	ID         int64
	Repo       string
	Number     int
	Kind       string
	Status     TaskStatus
	HeadSHA    string
	StartedAt  time.Time
	FinishedAt time.Time
	Result     string // JSON or error text
}

// Store wraps the SQLite database.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS prs (
  repo TEXT NOT NULL, number INTEGER NOT NULL,
  last_seen_head TEXT NOT NULL DEFAULT '',
  last_reviewed_sha TEXT NOT NULL DEFAULT '',
  approved_sha TEXT NOT NULL DEFAULT '',
  rounds INTEGER NOT NULL DEFAULT 0,
  ci_attempts INTEGER NOT NULL DEFAULT 0,
  conflict_attempts INTEGER NOT NULL DEFAULT 0,
  last_ci_signature TEXT NOT NULL DEFAULT '',
  stuck_reason TEXT NOT NULL DEFAULT '',
  stuck_head TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, number)
);
CREATE TABLE IF NOT EXISTS threads (
  repo TEXT NOT NULL, number INTEGER NOT NULL, thread_id TEXT NOT NULL,
  status TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', head_sha TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (repo, number, thread_id)
);
CREATE TABLE IF NOT EXISTS tasks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  repo TEXT NOT NULL, number INTEGER NOT NULL, kind TEXT NOT NULL,
  status TEXT NOT NULL, head_sha TEXT NOT NULL,
  started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL DEFAULT 0,
  result TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS tasks_pr ON tasks (repo, number, id);
CREATE TABLE IF NOT EXISTS ci_speed (
  repo TEXT PRIMARY KEY,
  checked_until INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS dep_graph (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  graph BLOB NOT NULL
);
`

// Open opens (creating if needed) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize writers; load is tiny
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	// Migrations for columns added after the first release.
	for _, col := range []string{
		`failures_reset_at INTEGER NOT NULL DEFAULT 0`,
		`stuck_ci_reason TEXT NOT NULL DEFAULT ''`,
		`stuck_conflicts_reason TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(`ALTER TABLE prs ADD COLUMN ` + col); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrating schema: %w", err)
		}
	}
	return &Store{db: db}, nil
}

// OpenReadOnly opens an existing database without creating or migrating it.
// It returns (nil, nil) if the file does not exist.
func OpenReadOnly(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		if strings.Contains(err.Error(), "unable to open") {
			return nil, nil
		}
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// PR returns the stored state for a PR, or a zero state (with Repo/Number set).
func (s *Store) PR(repo string, number int) (PRState, error) {
	st := PRState{Repo: repo, Number: number}
	if s == nil {
		return st, nil
	}
	var upd int64
	err := s.db.QueryRow(`SELECT last_seen_head, last_reviewed_sha, approved_sha, rounds, ci_attempts,
		conflict_attempts, last_ci_signature, stuck_reason, stuck_head, stuck_ci_reason,
		stuck_conflicts_reason, updated_at
		FROM prs WHERE repo=? AND number=?`, repo, number).Scan(
		&st.LastSeenHead, &st.LastReviewedSHA, &st.ApprovedSHA, &st.Rounds, &st.CIAttempts,
		&st.ConflictAttempts, &st.LastCISignature, &st.StuckReason, &st.StuckHead, &st.StuckCIReason,
		&st.StuckConflictsReason, &upd)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if upd != 0 {
		st.UpdatedAt = time.Unix(upd, 0)
	}
	return st, err
}

// SavePR upserts a PR's state.
func (s *Store) SavePR(st PRState) error {
	_, err := s.db.Exec(`INSERT INTO prs (repo, number, last_seen_head, last_reviewed_sha, approved_sha,
		rounds, ci_attempts, conflict_attempts, last_ci_signature, stuck_reason, stuck_head,
		stuck_ci_reason, stuck_conflicts_reason, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (repo, number) DO UPDATE SET
		last_seen_head=excluded.last_seen_head, last_reviewed_sha=excluded.last_reviewed_sha,
		approved_sha=excluded.approved_sha, rounds=excluded.rounds, ci_attempts=excluded.ci_attempts,
		conflict_attempts=excluded.conflict_attempts, last_ci_signature=excluded.last_ci_signature,
		stuck_reason=excluded.stuck_reason, stuck_head=excluded.stuck_head,
		stuck_ci_reason=excluded.stuck_ci_reason, stuck_conflicts_reason=excluded.stuck_conflicts_reason,
		updated_at=excluded.updated_at`,
		st.Repo, st.Number, st.LastSeenHead, st.LastReviewedSHA, st.ApprovedSHA, st.Rounds, st.CIAttempts,
		st.ConflictAttempts, st.LastCISignature, st.StuckReason, st.StuckHead, st.StuckCIReason,
		st.StuckConflictsReason, time.Now().Unix())
	return err
}

// Threads returns codebot's thread records for a PR, keyed by thread id.
func (s *Store) Threads(repo string, number int) (map[string]ThreadRecord, error) {
	out := map[string]ThreadRecord{}
	if s == nil {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT thread_id, status, note, head_sha FROM threads WHERE repo=? AND number=?`, repo, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r ThreadRecord
		if err := rows.Scan(&r.ThreadID, &r.Status, &r.Note, &r.HeadSHA); err != nil {
			return nil, err
		}
		out[r.ThreadID] = r
	}
	return out, rows.Err()
}

// SaveThread upserts a thread record.
func (s *Store) SaveThread(repo string, number int, r ThreadRecord) error {
	_, err := s.db.Exec(`INSERT INTO threads (repo, number, thread_id, status, note, head_sha, updated_at)
		VALUES (?,?,?,?,?,?,?) ON CONFLICT (repo, number, thread_id) DO UPDATE SET
		status=excluded.status, note=excluded.note, head_sha=excluded.head_sha, updated_at=excluded.updated_at`,
		repo, number, r.ThreadID, r.Status, r.Note, r.HeadSHA, time.Now().Unix())
	return err
}

// ClearThreads forgets all thread records for a PR (e.g. when unstuck).
func (s *Store) ClearThreads(repo string, number int) error {
	_, err := s.db.Exec(`DELETE FROM threads WHERE repo=? AND number=?`, repo, number)
	return err
}

// ResetFailures makes earlier failed tasks stop counting toward
// limits.max_task_failures (e.g. when a human unsticks the PR).
func (s *Store) ResetFailures(repo string, number int) error {
	_, err := s.db.Exec(`INSERT INTO prs (repo, number, failures_reset_at) VALUES (?,?,?)
		ON CONFLICT (repo, number) DO UPDATE SET failures_reset_at=excluded.failures_reset_at`,
		repo, number, time.Now().Unix())
	return err
}

// StartTask records a new running task and returns its id.
func (s *Store) StartTask(repo string, number int, kind, headSHA string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO tasks (repo, number, kind, status, head_sha, started_at) VALUES (?,?,?,?,?,?)`,
		repo, number, kind, TaskRunning, headSHA, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishTask sets a task's final status and result.
func (s *Store) FinishTask(id int64, status TaskStatus, result string) error {
	_, err := s.db.Exec(`UPDATE tasks SET status=?, result=?, finished_at=? WHERE id=?`,
		status, result, time.Now().Unix(), id)
	return err
}

// AbortRunning marks every running task aborted (used at startup after a crash
// or walltime kill) and returns how many there were.
func (s *Store) AbortRunning(reason string) (int64, error) {
	res, err := s.db.Exec(`UPDATE tasks SET status=?, result=?, finished_at=? WHERE status=?`,
		TaskAborted, reason, time.Now().Unix(), TaskRunning)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecentTasks returns the most recent tasks, newest first.
func (s *Store) RecentTasks(limit int) ([]Task, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT id, repo, number, kind, status, head_sha, started_at, finished_at, result
		FROM tasks ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		var st, fin int64
		if err := rows.Scan(&t.ID, &t.Repo, &t.Number, &t.Kind, &t.Status, &t.HeadSHA, &st, &fin, &t.Result); err != nil {
			return nil, err
		}
		t.StartedAt = time.Unix(st, 0)
		if fin != 0 {
			t.FinishedAt = time.Unix(fin, 0)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ConsecutiveFailures counts the most recent tasks of a kind for a PR at a
// given head that failed, stopping at the first that did not.
func (s *Store) ConsecutiveFailures(repo string, number int, kind, headSHA string) (int, error) {
	// Failures before the last reset (human push or unstick) don't count.
	rows, err := s.db.Query(`SELECT status, head_sha FROM tasks WHERE repo=? AND number=? AND kind=?
		AND started_at >= COALESCE((SELECT failures_reset_at FROM prs WHERE repo=? AND number=?), 0)
		ORDER BY id DESC LIMIT 20`, repo, number, kind, repo, number)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var status, head string
		if err := rows.Scan(&status, &head); err != nil {
			return 0, err
		}
		if status == string(TaskAborted) {
			continue // restarts and races don't count either way
		}
		if status != string(TaskFailed) || head != headSHA {
			break
		}
		n++
	}
	return n, rows.Err()
}

// RunningTask returns the kind of a running task for a PR, or "".
func (s *Store) RunningTask(repo string, number int) (string, error) {
	if s == nil {
		return "", nil
	}
	var kind string
	err := s.db.QueryRow(`SELECT kind FROM tasks WHERE repo=? AND number=? AND status=? ORDER BY id DESC LIMIT 1`,
		repo, number, TaskRunning).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return kind, err
}

// LastFailure returns when the most recent task of a kind for a PR finished,
// if it failed; zero time otherwise.
func (s *Store) LastFailure(repo string, number int, kind string) (time.Time, error) {
	var status string
	var fin int64
	err := s.db.QueryRow(`SELECT status, finished_at FROM tasks WHERE repo=? AND number=? AND kind=?
		AND status != ? ORDER BY id DESC LIMIT 1`, repo, number, kind, TaskAborted).Scan(&status, &fin)
	if errors.Is(err, sql.ErrNoRows) || status != string(TaskFailed) || fin == 0 {
		return time.Time{}, nil
	}
	return time.Unix(fin, 0), err
}

// LastTaskFinished returns when the PR's most recent finished task ended,
// or zero time if it never had one.
func (s *Store) LastTaskFinished(repo string, number int) (time.Time, error) {
	var fin sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(finished_at) FROM tasks WHERE repo=? AND number=? AND finished_at > 0`,
		repo, number).Scan(&fin)
	if err != nil || !fin.Valid {
		return time.Time{}, err
	}
	return time.Unix(fin.Int64, 0), nil
}

// CISpeedCheckedUntil returns the end of the window the last CI speed check
// of a repo covered (zero if it was never checked).
func (s *Store) CISpeedCheckedUntil(repo string) (time.Time, error) {
	var ts int64
	err := s.db.QueryRow(`SELECT checked_until FROM ci_speed WHERE repo=?`, repo).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(ts, 0), nil
}

// SetCISpeedCheckedUntil records that a repo's CI jobs up to t have been checked.
func (s *Store) SetCISpeedCheckedUntil(repo string, t time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ci_speed (repo, checked_until) VALUES (?,?)
ON CONFLICT(repo) DO UPDATE SET checked_until=excluded.checked_until`, repo, t.Unix())
	return err
}

// Graph returns the saved PR dependency graph (JSON), or nil if there is none.
func (s *Store) Graph() ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	var b []byte
	err := s.db.QueryRow(`SELECT graph FROM dep_graph WHERE id=1`).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) || err != nil && strings.Contains(err.Error(), "no such table") {
		return nil, nil // the table is missing if an older version made the database and it was opened read-only
	}
	return b, err
}

// SaveGraph replaces the saved PR dependency graph.
func (s *Store) SaveGraph(b []byte) error {
	_, err := s.db.Exec(`INSERT INTO dep_graph (id, graph) VALUES (1,?)
		ON CONFLICT(id) DO UPDATE SET graph=excluded.graph`, b)
	return err
}
