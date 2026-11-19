package store

import (
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Commit event kinds: what created the row. Webhook events carry GitLab's
// object_kind; manual triggers record their own kind. The event lives on the
// commit (not the task): it is a property of the code revision entering the
// matrix, while the task's Trigger column records the dispatch mechanism
// (webhook / manual / manual-yaml). A deduplicated row is RESTAMPED: the
// later recording refreshes the row's event, ref and message in place (see
// restampCommit), so an already-pushed SHA re-recorded by an MR or a tag push
// requeues the existing row under the newer event instead of duplicating it.
// Fields the later event does not carry are left as they were.
const (
	CommitEventPush         = "push"
	CommitEventTagPush      = "tag_push"
	CommitEventMergeRequest = "merge_request"
	CommitEventManual       = "manual"
	CommitEventManualYAML   = "manual_yaml"
)

// Commit records a git push received via the GitLab webhook — the code
// revision a column of the test dashboard corresponds to. (repo, sha) is
// NOT unique: manual triggers record one row per dispatch of the same SHA
// (each gets its own matrix row); webhook pushes still deduplicate through
// GetOrCreateCommit.
type Commit struct {
	ID      int64  `gorm:"primaryKey"`
	Repo    string `gorm:"index:idx_commits_repo_sha;not null"` // project path, e.g. "group/md-code"
	SHA     string `gorm:"index:idx_commits_repo_sha;not null"` // the pushed commit id
	Ref     string `gorm:"not null;default:''"`                 // branch name, e.g. "main"
	Author  string `gorm:"not null;default:''"`                 // the pushing user
	Message string `gorm:"not null;default:''"`                 // head commit title
	Event   string `gorm:"not null;default:''"`                 // what created the row: push | tag_push | merge_request | manual | manual_yaml (CommitEvent*)
	// TargetBranch is the branch a merge request event would merge into (GitLab
	// object_attributes.target_branch); empty for every other event. Stage
	// filters match a merge request against it — "run the long regression where
	// the code will land" — so it is stored with the row like Ref is.
	TargetBranch string    `gorm:"not null;default:''"`
	PushedAt     time.Time `gorm:"not null"` // when the push was received
	CreatedAt    time.Time

	// DispatchError is why this commit produced no task graph: the message
	// the webhook caller sees as dispatchError (the yaml could not be read or
	// parsed, no entry matched an environment), kept on the row so the
	// dashboard can explain an empty column long after the response is gone.
	// Empty means a graph was created, or that no dispatch was attempted at
	// all — a push to a repository other than the configured code repo.
	DispatchError string `gorm:"not null;default:''"`
}

// maxDispatchErrorLen caps the stored dispatch message. A git or SSH failure
// can carry an arbitrarily long stderr dump, and the column feeds a
// dashboard tooltip, not a log file.
const maxDispatchErrorLen = 2000

// --- Commit queries ---

// CreateCommit inserts a commit record.
func (s *Store) CreateCommit(c *Commit) error {
	return s.DB.Create(c).Error
}

// RecordCommit records an inbound event's commit under the site's
// repeated-commit policy. Requeue (the default, and what an unknown policy
// falls back to) deduplicates on (repo, sha) and restamps the stored row, so
// the revision keeps one row — see GetOrCreateCommit. The fork policies always
// insert a fresh row, so the event gets a matrix row and a task graph of its
// own and the earlier one is left exactly as it was; the caller dispatches that
// row, and — for CommitOverlapForkCancel — cancels the earlier rows' unfinished
// work afterwards.
func (s *Store) RecordCommit(c *Commit, policy string) (created bool, err error) {
	switch policy {
	case CommitOverlapFork, CommitOverlapForkCancel:
		if err := s.CreateCommit(c); err != nil {
			return false, err
		}
		return true, nil
	}
	return s.GetOrCreateCommit(c)
}

// PriorCommits returns the commit rows of earlier recordings of one revision
// (repo + sha), newest first, excluding the row given by exceptID — the
// candidates a fork-cancel policy cancels once the new row has its graph.
func (s *Store) PriorCommits(repo, sha string, exceptID int64) ([]Commit, error) {
	var commits []Commit
	err := s.DB.Where("repo = ? AND sha = ? AND id <> ?", repo, sha, exceptID).
		Order("id DESC").Find(&commits).Error
	return commits, err
}

// GetOrCreateCommit returns the commit for (repo, sha), inserting a new row
// when none exists yet. create reports whether a new row was inserted.
// Re-recording an existing row (a tag push of a pushed SHA, a merge of a
// pushed branch, a manual-yaml dispatch) restamps the event — and ref/message
// when the new recording provides them — so the row reflects the event that
// currently tests it; callers passing an empty event (a plain re-dispatch)
// leave the stored one alone.
func (s *Store) GetOrCreateCommit(c *Commit) (created bool, err error) {
	incoming := *c
	err = s.DB.Where("repo = ? AND sha = ?", c.Repo, c.SHA).First(c).Error
	if err == nil {
		restampCommit(s.DB, c, incoming)
		return false, nil
	}
	if err != ErrNotFound {
		return false, err
	}
	if err := s.DB.Create(c).Error; err != nil {
		// A concurrent push may have created it first; load then.
		if lerr := s.DB.Where("repo = ? AND sha = ?", c.Repo, c.SHA).First(c).Error; lerr == nil {
			restampCommit(s.DB, c, incoming)
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// restampCommit updates the event (and ref/message) of an existing commit row
// from a newer recording of the same SHA, in place. Empty fields in the
// incoming recording never overwrite stored values.
func restampCommit(db *gorm.DB, stored *Commit, incoming Commit) {
	updates := map[string]any{}
	if incoming.Event != "" && incoming.Event != stored.Event {
		updates["event"] = incoming.Event
	}
	if incoming.Ref != "" && incoming.Ref != stored.Ref {
		updates["ref"] = incoming.Ref
	}
	if incoming.TargetBranch != "" && incoming.TargetBranch != stored.TargetBranch {
		updates["target_branch"] = incoming.TargetBranch
	}
	if incoming.Message != "" && incoming.Message != stored.Message {
		updates["message"] = incoming.Message
	}
	if len(updates) == 0 {
		return
	}
	if err := db.Model(stored).Updates(updates).Error; err == nil {
		if v, ok := updates["event"]; ok {
			stored.Event, _ = v.(string)
		}
		if v, ok := updates["ref"]; ok {
			stored.Ref, _ = v.(string)
		}
		if v, ok := updates["target_branch"]; ok {
			stored.TargetBranch, _ = v.(string)
		}
		if v, ok := updates["message"]; ok {
			stored.Message, _ = v.(string)
		}
	}
}

// SetCommitDispatchError records (or, with an empty message, clears) why a
// commit produced no task graph. It writes the single column rather than
// saving the whole row, so a concurrent update of the other fields — a
// re-recorded push restamping its event, for one — is not clobbered. The
// message is truncated to maxDispatchErrorLen.
func (s *Store) SetCommitDispatchError(id int64, msg string) error {
	msg = strings.TrimSpace(msg)
	if len(msg) > maxDispatchErrorLen {
		msg = msg[:maxDispatchErrorLen]
	}
	return s.DB.Model(&Commit{}).Where("id = ?", id).
		Update("dispatch_error", msg).Error
}

// GetCommitByID loads a commit by its internal id.
func (s *Store) GetCommitByID(id int64) (*Commit, error) {
	var c Commit
	if err := s.DB.First(&c, id).Error; err != nil {
		return nil, err
	}
	return &c, nil
}

// ListCommits returns up to limit most-recent commits for repo (or for all
// repositories when repo is empty), newest first.
func (s *Store) ListCommits(repo string, limit int) ([]Commit, error) {
	return s.ListCommitsPage(repo, limit, 0)
}

// ListCommitsPage returns one page of the commit history for repo (or for all
// repositories when repo is empty), newest first — the same order ListCommits
// uses, with an offset, so a client can walk the whole history instead of only
// its newest slice. The order is total (pushed_at, then id), so consecutive
// pages never overlap or skip a row.
func (s *Store) ListCommitsPage(repo string, limit, offset int) ([]Commit, error) {
	q := s.DB
	if repo != "" {
		q = q.Where("repo = ?", repo)
	}
	var commits []Commit
	if err := q.Order("pushed_at DESC, id DESC").Limit(limit).Offset(offset).Find(&commits).Error; err != nil {
		return nil, err
	}
	return commits, nil
}

// CountCommits is how many commit rows repo has (all repositories when repo is
// empty): the number a paged client needs to say which slice of the history it
// is showing, and to know where the last page is.
func (s *Store) CountCommits(repo string) (int64, error) {
	q := s.DB.Model(&Commit{})
	if repo != "" {
		q = q.Where("repo = ?", repo)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// SupersededCommitIDs returns the subset of ids that have a newer row of the
// same revision (same repo and sha): a manual re-dispatch and the fork
// policies record one row per dispatch, and every row but the newest is
// history. The question is answered against the whole table rather than
// against the rows a client happens to be looking at, so a duplicate pair
// split by a page boundary is still labeled.
func (s *Store) SupersededCommitIDs(ids []int64) (map[int64]bool, error) {
	superseded := map[int64]bool{}
	if len(ids) == 0 {
		return superseded, nil
	}
	var rows []struct{ ID int64 }
	// "Newer" is the same comparison the page order uses: later push time
	// first, id as the tie-break (two rows recorded in the same second).
	err := s.DB.Model(&Commit{}).
		Select("commits.id").
		Joins("JOIN commits AS newer ON newer.repo = commits.repo AND newer.sha = commits.sha"+
			" AND (newer.pushed_at > commits.pushed_at"+
			" OR (newer.pushed_at = commits.pushed_at AND newer.id > commits.id))").
		Where("commits.id IN ?", ids).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		superseded[r.ID] = true
	}
	return superseded, nil
}

// RepoPath extracts the "group/project" path from a repository location as
// used in the site config — an https URL, an SSH remote, or a bare
// "host/group/project" string. It is used to match webhook payloads (which
// carry path_with_namespace) against the configured code repository.
//
// A bare location with a single "/" is the path itself, not host/project:
// GitLab paths are always namespace/project, so "group/code" is what the
// payload carries and what the dashboard filters on, while a bare
// "host/group/code" (or "host:group/code") hides the host in a first segment
// the payload never mentions.
func RepoPath(location string) string {
	loc := strings.TrimSpace(location)
	if loc == "" {
		return ""
	}

	var path string
	switch {
	case strings.Contains(loc, "://"):
		// http(s)://host/group/code or ssh://user@host:port/group/code.
		if u, err := url.Parse(loc); err == nil {
			path = u.Path
		}
	case strings.Contains(loc, "@") && strings.Contains(loc, ":"):
		// scp-style remote: git@host:group/code.
		if i := strings.LastIndexByte(loc, ':'); i >= 0 {
			path = loc[i+1:]
		}
	default:
		// Bare "host/group/code", "host:group/code" or "group/code". Only a
		// colon (explicit host:path) or a further "/" makes the first segment
		// a host; on its own a single "/" leaves the whole value as the path.
		switch i := strings.IndexAny(loc, "/:"); {
		case i < 0:
			// A single segment: no path to extract.
		case loc[i] == ':' || strings.Contains(loc[i+1:], "/"):
			path = loc[i+1:]
		default:
			path = loc
		}
	}
	return strings.Trim(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
}
