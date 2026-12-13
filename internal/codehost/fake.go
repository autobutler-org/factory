package codehost

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Fake is an in-memory Host for tests. It makes no network calls. Set its
// exported fields before handing it to the code under test, and read what
// that code did with Comments, Merged, and Enqueued. The zero Fake is a
// repository on main with no pull requests, no check runs, no merge queue,
// and no branch protection.
type Fake struct {
	// Repo is "owner/name", used in the URLs of opened pull requests. Empty
	// is "o/r".
	Repo string
	// Default is the default branch. Empty is "main".
	Default string
	// Pulls are numbered by position: Pulls[0] is pull request 1.
	Pulls []Pull
	// Checks are the check runs every commit has.
	Checks []CheckRun
	// Logs are the Actions job logs by job ID. A job without one is an error.
	Logs map[int64]string
	// QueueID, when set, is the node ID QueuedPull returns: the base branch
	// has a merge queue.
	QueueID string
	// Protections is the branch protection by branch.
	Protections map[string]Protection
	// Files are the default branch's files by path, for ReadFile. ReadErr,
	// when set, is the error every ReadFile returns, as in an outage.
	Files   map[string]string
	ReadErr error
	// HeadChecks are the checks PullStatus reports, by the pull request's
	// Head.Sha, so a new head has none of its predecessor's. Required are the
	// required check names, and Approved the approved pull request numbers.
	HeadChecks map[string][]Check
	Required   []string
	Approved   []int
	// StatusErr, when set, is the error every PullStatus returns.
	StatusErr error

	mu            sync.Mutex
	comments      map[int][]IssueComment
	nextCommentID int64
	merged        []int
	enqueued      []string
}

var _ Host = (*Fake)(nil)

func (f *Fake) DefaultBranch(context.Context) (string, error) {
	if f.Default == "" {
		return "main", nil
	}
	return f.Default, nil
}

// FindPull returns the last matching pull request, as GitHub lists the
// newest first.
func (f *Fake) FindPull(_ context.Context, branch, state string) (Pull, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range slices.Backward(f.Pulls) {
		if p.Head.Ref == branch && (state == "all" || state == p.State) {
			return p, true, nil
		}
	}
	return Pull{}, false, nil
}

func (f *Fake) OpenPull(_ context.Context, title, body, head, base string) (Pull, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo := f.Repo
	if repo == "" {
		repo = "o/r"
	}
	n := len(f.Pulls) + 1
	p := Pull{Number: n, Title: title, Body: body, HTMLURL: fmt.Sprintf("https://github.test/%s/pull/%d", repo, n), State: "open"}
	p.Head.Ref, p.Base.Ref = head, base
	f.Pulls = append(f.Pulls, p)
	return p, nil
}

func (f *Fake) Comment(ctx context.Context, number int, body string) error {
	_, err := f.CreateComment(ctx, number, body)
	return err
}

func (f *Fake) ListComments(_ context.Context, number int) ([]IssueComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.comments[number]), nil
}

func (f *Fake) CreateComment(_ context.Context, number int, body string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.comments == nil {
		f.comments = map[int][]IssueComment{}
	}
	f.nextCommentID++
	id := f.nextCommentID
	f.comments[number] = append(f.comments[number], IssueComment{ID: id, Body: body})
	return id, nil
}

func (f *Fake) UpdateComment(_ context.Context, commentID int64, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for num, list := range f.comments {
		for i := range list {
			if list[i].ID == commentID {
				f.comments[num][i].Body = body
				return nil
			}
		}
	}
	return fmt.Errorf("comment %d: %w", commentID, ErrCommentNotFound)
}

func (f *Fake) CheckRuns(context.Context, string) ([]CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Checks), nil
}

func (f *Fake) JobLog(_ context.Context, id int64) ([]byte, error) {
	log, ok := f.Logs[id]
	if !ok {
		return nil, fmt.Errorf("no log for job %d", id)
	}
	return []byte(log), nil
}

func (f *Fake) QueuedPull(context.Context, int) (string, error) { return f.QueueID, nil }

func (f *Fake) EnqueuePull(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, id)
	return nil
}

func (f *Fake) MergePull(_ context.Context, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merged = append(f.merged, number)
	if number >= 1 && number <= len(f.Pulls) {
		f.Pulls[number-1].State = "closed"
		f.Pulls[number-1].MergedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return nil
}

func (f *Fake) Protection(_ context.Context, branch string) (Protection, error) {
	return f.Protections[branch], nil
}

func (f *Fake) RetargetPull(_ context.Context, number int, base string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if number < 1 || number > len(f.Pulls) {
		return fmt.Errorf("no pull request %d", number)
	}
	f.Pulls[number-1].Base.Ref = base
	return nil
}

func (f *Fake) UpdatePull(_ context.Context, number int, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if number < 1 || number > len(f.Pulls) {
		return fmt.Errorf("no pull request %d", number)
	}
	f.Pulls[number-1].Title, f.Pulls[number-1].Body = title, body
	return nil
}

// Comments returns the comments posted so far by pull request number.
func (f *Fake) Comments() map[int][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.comments == nil {
		return nil
	}
	out := make(map[int][]string, len(f.comments))
	for k, v := range f.comments {
		bodies := make([]string, len(v))
		for i, c := range v {
			bodies[i] = c.Body
		}
		out[k] = bodies
	}
	return out
}

// Merged returns the pull request numbers merged so far.
func (f *Fake) Merged() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.merged)
}

// Enqueued returns the node IDs added to the merge queue so far.
func (f *Fake) Enqueued() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.enqueued)
}

// FakeCommit is the commit Fake.ReadFile reports.
const FakeCommit = "fa4efa4efa4efa4efa4efa4efa4efa4efa4efa4e"

// ReadFile reads Files, whatever the branch.
func (f *Fake) ReadFile(_ context.Context, _, path string) (File, error) {
	if f.ReadErr != nil {
		return File{}, f.ReadErr
	}
	content, ok := f.Files[path]
	if !ok {
		return File{}, fmt.Errorf("%s: %w", path, ErrFileNotFound)
	}
	return File{Content: []byte(content), Commit: FakeCommit}, nil
}

// PullStatus reads Pulls[number-1] with HeadChecks of its head.
func (f *Fake) PullStatus(_ context.Context, number int) (PullStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StatusErr != nil {
		return PullStatus{}, f.StatusErr
	}
	if number < 1 || number > len(f.Pulls) {
		return PullStatus{}, fmt.Errorf("no pull request %d", number)
	}
	p := f.Pulls[number-1]
	st := PullStatus{
		State: PullOpen, Head: p.Head.Sha, Approved: slices.Contains(f.Approved, number),
		Required: slices.Clone(f.Required), Checks: slices.Clone(f.HeadChecks[p.Head.Sha]),
	}
	switch {
	case p.MergedAt != "":
		st.State = PullMerged
	case p.State == "closed":
		st.State = PullClosed
	}
	return st, nil
}
