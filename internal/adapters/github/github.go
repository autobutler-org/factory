// Package github is the GitHub input adapter (#7): it verifies GitHub's
// webhook deliveries (X-Hub-Signature-256) and translates issues,
// issue_dependencies, pull_request and pull_request_review events into
// adapters.Change values. An issue's external ID is "owner/repo#number".
// For the delivery metrics (#23) it also maps deployment_status and release
// events to deployments, and a merged pull request whose body says
// "Reverts owner/repo#N" to a revert of that pull request.
//
// An issue becomes factory work only once it carries one of the state labels
// (LabelPrefix plus design, ready or blocked), so a repository's ordinary
// issues stay out; deliveries from an owner not on the allowlist are
// rejected. Parse is pure: it reads the payload and headers and decides
// nothing that needs the database, so a pull request is matched to its item
// when the Changes are applied. Resolve reads one issue from GitHub's API by
// its URL, with an issues-only token from Config.Token, for an enqueue by
// reference (#18). The package does not apply Changes or write anything back
// to GitHub; it is the only package that knows GitHub's payloads and headers.
package github

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/work"
)

// Source is the adapter's source, and the source of the items it creates.
const Source = "github"

var (
	// ErrBadSignature is returned when a delivery's X-Hub-Signature-256 is
	// missing or does not match the payload and the secret.
	ErrBadSignature = errors.New("webhook signature is missing or invalid")
	// ErrNotAllowed is returned for a delivery from a repository whose owner
	// is not on the allowlist.
	ErrNotAllowed = errors.New("the repository's owner is not on the allowlist")
)

// Config is how the adapter is set up.
type Config struct {
	// Secret is the webhook's secret.
	Secret []byte
	// Orgs are the repository owners (organizations or users) whose
	// deliveries are taken, matched without regard to case.
	Orgs []string
	// LabelPrefix names the state labels: LabelPrefix plus design, ready
	// and blocked, such as factory:ready.
	LabelPrefix string
	// API is GitHub's REST API base URL, which Resolve reads issues from.
	API string
	// Token returns a token that reads repo's issues. Nil leaves Resolve
	// unable to read GitHub.
	Token func(ctx context.Context, repo string) (string, error)
	// HTTP is the client Resolve uses; nil means http.DefaultClient.
	HTTP *http.Client
}

// Adapter is the GitHub adapter.
type Adapter struct {
	cfg Config
}

// New returns the adapter for cfg.
func New(cfg Config) Adapter { return Adapter{cfg: cfg} }

// Source is "github".
func (Adapter) Source() string { return Source }

// Verify checks X-Hub-Signature-256 against body and the secret. It is
// ported from schmeide's VerifySignature. An adapter with no secret accepts
// nothing.
func (a Adapter) Verify(r *http.Request, body []byte) error {
	header := r.Header.Get("X-Hub-Signature-256")
	got, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if len(a.cfg.Secret) == 0 || err != nil || !strings.HasPrefix(header, "sha256=") {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, a.cfg.Secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// The parts of GitHub's payloads the adapter reads.
type (
	label struct {
		Name string `json:"name"`
	}
	issue struct {
		Number        int     `json:"number"`
		Title         string  `json:"title"`
		Body          string  `json:"body"`
		HTMLURL       string  `json:"html_url"`
		RepositoryURL string  `json:"repository_url"`
		StateReason   string  `json:"state_reason"`
		Labels        []label `json:"labels"`
	}
	pullRequest struct {
		HTMLURL  string     `json:"html_url"`
		Body     string     `json:"body"`
		Draft    bool       `json:"draft"`
		Merged   bool       `json:"merged"`
		MergedAt *time.Time `json:"merged_at"`
		Head     struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	}
	payload struct {
		Action     string `json:"action"`
		Repository struct {
			FullName string `json:"full_name"`
			Owner    struct {
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"repository"`
		Label         label       `json:"label"`
		Issue         issue       `json:"issue"`
		BlockedIssue  issue       `json:"blocked_issue"`
		BlockingIssue issue       `json:"blocking_issue"`
		PullRequest   pullRequest `json:"pull_request"`
		Review        struct {
			State string `json:"state"`
		} `json:"review"`
		Deployment struct {
			ID          int64     `json:"id"`
			Environment string    `json:"environment"`
			SHA         string    `json:"sha"`
			CreatedAt   time.Time `json:"created_at"`
		} `json:"deployment"`
		DeploymentStatus struct {
			State       string    `json:"state"`
			Environment string    `json:"environment"`
			TargetURL   string    `json:"target_url"`
			LogURL      string    `json:"log_url"`
			CreatedAt   time.Time `json:"created_at"`
		} `json:"deployment_status"`
		Release struct {
			ID          int64      `json:"id"`
			HTMLURL     string     `json:"html_url"`
			Draft       bool       `json:"draft"`
			Prerelease  bool       `json:"prerelease"`
			PublishedAt *time.Time `json:"published_at"`
		} `json:"release"`
	}
)

// ReleaseEnvironment is the environment a published release is recorded
// as deployed to; a repository that ships by release lists it in its
// production environments.
const ReleaseEnvironment = "release"

// Parse returns X-GitHub-Delivery and the Changes the event asks for. An
// event it does not map returns no Changes.
func (a Adapter) Parse(r *http.Request, body []byte) (string, []adapters.Change, error) {
	id := r.Header.Get("X-Github-Delivery")
	if id == "" {
		return "", nil, errors.New("the delivery has no X-GitHub-Delivery header")
	}
	event := r.Header.Get("X-Github-Event")
	if !slices.Contains([]string{"issues", "issue_dependencies", "pull_request", "pull_request_review", "deployment_status", "release"}, event) {
		return id, nil, nil
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		return id, nil, fmt.Errorf("the payload is %q: set the webhook's content type to application/json", mt)
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return id, nil, fmt.Errorf("decode the %s payload: %w", event, err)
	}
	if !slices.ContainsFunc(a.cfg.Orgs, func(org string) bool { return strings.EqualFold(org, p.Repository.Owner.Login) }) {
		return id, nil, fmt.Errorf("%s: %w", p.Repository.FullName, ErrNotAllowed)
	}
	switch event {
	case "issues":
		return id, a.issues(p), nil
	case "issue_dependencies":
		return id, dependencies(p), nil
	case "pull_request":
		return id, pulls(p), nil
	case "deployment_status":
		return id, deploymentStatus(p), nil
	case "release":
		return id, releases(p), nil
	}
	return id, reviews(p), nil
}

// deploymentStatus maps a deployment's final status: success, or failure
// and error as failure. The statuses before it (queued, in_progress) and
// after it (inactive, when a newer deployment replaces it) are left alone.
// GitHub's deployment IDs are unique across repositories.
func deploymentStatus(p payload) []adapters.Change {
	status := map[string]string{"success": work.DeploySuccess, "failure": work.DeployFailure, "error": work.DeployFailure}[p.DeploymentStatus.State]
	if status == "" {
		return nil
	}
	d, s := p.Deployment, p.DeploymentStatus
	started := d.CreatedAt
	return []adapters.Change{{Kind: adapters.Deployment, Deploy: adapters.Deploy{
		Repo: p.Repository.FullName, Environment: cmp.Or(s.Environment, d.Environment), SHA: d.SHA, Status: status,
		StartedAt: &started, FinishedAt: s.CreatedAt, ExternalID: strconv.FormatInt(d.ID, 10), URL: cmp.Or(s.LogURL, s.TargetURL),
	}}}
}

// releases maps a published release that is neither a draft nor a
// prerelease to a successful deployment to ReleaseEnvironment.
func releases(p payload) []adapters.Change {
	r := p.Release
	if p.Action != "published" || r.Draft || r.Prerelease || r.PublishedAt == nil {
		return nil
	}
	return []adapters.Change{{Kind: adapters.Deployment, Deploy: adapters.Deploy{
		Repo: p.Repository.FullName, Environment: ReleaseEnvironment, Status: work.DeploySuccess,
		FinishedAt: *r.PublishedAt, ExternalID: "release/" + strconv.FormatInt(r.ID, 10), URL: r.HTMLURL,
	}}}
}

func (a Adapter) issues(p payload) []adapters.Change {
	design, ready, blocked := a.cfg.LabelPrefix+"design", a.cfg.LabelPrefix+"ready", a.cfg.LabelPrefix+"blocked"
	i := p.Issue
	externalID := p.Repository.FullName + "#" + strconv.Itoa(i.Number)
	has := func(name string) bool {
		return slices.ContainsFunc(i.Labels, func(l label) bool { return l.Name == name })
	}
	// The open state the labels name: ready over design.
	open := work.Design
	if has(ready) {
		open = work.Ready
	}
	upsert := adapters.Change{
		Kind: adapters.Upsert, ExternalID: externalID, ExternalURL: i.HTMLURL,
		Title: i.Title, Body: i.Body, Repos: []string{p.Repository.FullName}, State: open,
	}
	to := func(state, reason string) adapters.Change {
		return adapters.Change{Kind: adapters.Transition, ExternalID: externalID, To: state, Reason: reason}
	}
	switch {
	case p.Action == "labeled" && (p.Label.Name == design || p.Label.Name == ready):
		state := strings.TrimPrefix(p.Label.Name, a.cfg.LabelPrefix)
		upsert.State = state
		return []adapters.Change{upsert, to(state, "labeled "+p.Label.Name)}
	case p.Action == "labeled" && p.Label.Name == blocked:
		return []adapters.Change{to(work.Blocked, "labeled "+blocked)}
	case p.Action == "unlabeled" && p.Label.Name == blocked:
		return []adapters.Change{to(open, "unlabeled "+blocked)}
	case p.Action == "edited" && (has(design) || has(ready) || has(blocked)):
		return []adapters.Change{upsert}
	case p.Action == "closed" && i.StateReason == "completed":
		return []adapters.Change{to(work.Completed, "closed as completed")}
	case p.Action == "closed":
		return []adapters.Change{to(work.WontFix, "closed as "+i.StateReason)}
	case p.Action == "reopened":
		return []adapters.Change{to(work.Design, "reopened")}
	}
	return nil
}

// dependencies maps blocked_by_added and blocked_by_removed. GitHub also
// sends the same link to the blocking issue's repository as blocking_added
// and blocking_removed, which are left alone so a link is applied once.
func dependencies(p payload) []adapters.Change {
	c := adapters.Change{ExternalID: issueID(p.BlockedIssue), BlockedBy: issueID(p.BlockingIssue)}
	switch p.Action {
	case "blocked_by_added":
		c.Kind = adapters.AddDependency
	case "blocked_by_removed":
		c.Kind = adapters.RemoveDependency
	default:
		return nil
	}
	return []adapters.Change{c}
}

// issueID is an issue's external ID, read from its own repository URL
// (https://api.github.com/repos/owner/repo), since a dependency may cross
// repositories.
func issueID(i issue) string {
	parts := strings.Split(strings.TrimRight(i.RepositoryURL, "/"), "/")
	if len(parts) < 2 {
		return "#" + strconv.Itoa(i.Number)
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1] + "#" + strconv.Itoa(i.Number)
}

func pulls(p payload) []adapters.Change {
	pr := p.PullRequest
	pull := adapters.Pull{Repo: p.Repository.FullName, URL: pr.HTMLURL, Branch: pr.Head.Ref, SHA: pr.Head.SHA}
	switch {
	case (p.Action == "opened" && !pr.Draft) || p.Action == "ready_for_review":
		pull.Status = work.OutputOpen
		linked := closes(p.Repository.FullName, pr.Body)
		if len(linked) == 0 {
			return []adapters.Change{{Kind: adapters.Output, Pull: pull}}
		}
		changes := make([]adapters.Change, 0, len(linked))
		for _, externalID := range linked {
			changes = append(changes, adapters.Change{Kind: adapters.Output, ExternalID: externalID, Pull: pull})
		}
		return changes
	case p.Action == "closed" && pr.Merged:
		pull.Status, pull.MergedAt = work.OutputMerged, pr.MergedAt
		changes := []adapters.Change{{Kind: adapters.Output, Pull: pull}}
		at := time.Time{}
		if pr.MergedAt != nil {
			at = *pr.MergedAt
		}
		for _, m := range revertOf.FindAllStringSubmatch(pr.Body, -1) {
			changes = append(changes, adapters.Change{
				Kind: adapters.Revert, ExternalURL: pr.HTMLURL, At: at,
				Pull: adapters.Pull{Repo: m[1], URL: "https://github.com/" + m[1] + "/pull/" + m[2]},
			})
		}
		return changes
	case p.Action == "closed":
		pull.Status = work.OutputClosed
	default:
		return nil
	}
	return []adapters.Change{{Kind: adapters.Output, Pull: pull}}
}

func reviews(p payload) []adapters.Change {
	if p.Action != "submitted" || p.Review.State != "changes_requested" {
		return nil
	}
	url := p.PullRequest.HTMLURL
	return []adapters.Change{{
		Kind: adapters.Transition, Pull: adapters.Pull{Repo: p.Repository.FullName, URL: url},
		To: work.InProgress, Reason: "changes requested on " + url,
	}}
}

// revertOf matches the line GitHub's Revert button writes into a revert's
// body: "Reverts owner/repo#12".
var revertOf = regexp.MustCompile(`(?m)^Reverts ([\w.-]+/[\w.-]+)#(\d+)\s*$`)

// closingKeyword matches GitHub's closing keywords: "Closes #12",
// "fixes: owner/repo#12".
var closingKeyword = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+([\w.-]+/[\w.-]+)?#(\d+)\b`)

// closes returns the external IDs of the issues a pull request body in repo
// closes, in order, once each.
func closes(repo, body string) []string {
	var ids []string
	for _, m := range closingKeyword.FindAllStringSubmatch(body, -1) {
		target := m[1]
		if target == "" {
			target = repo
		}
		if id := target + "#" + m[2]; !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// issueRef matches the web URL of an issue on github.com.
var issueRef = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+)/issues/(\d+)/?$`)

// RefForm is the reference Resolve takes.
func (Adapter) RefForm() string { return "https://github.com/OWNER/REPO/issues/NUMBER" }

// Resolve reads the issue at ref, an issue's URL on github.com, from
// GitHub's API with an issues-only token for its repository. With Orgs set,
// an issue of any other owner is refused before GitHub is called.
//
// ponytail: github.com URLs only; a GitHub Enterprise host would come from
// Config.API when someone runs one.
func (a Adapter) Resolve(ctx context.Context, ref string) (adapters.Change, error) {
	m := issueRef.FindStringSubmatch(ref)
	if m == nil {
		return adapters.Change{}, adapters.ErrUnknownRef
	}
	repo, number := m[1], m[2]
	owner, _, _ := strings.Cut(repo, "/")
	if len(a.cfg.Orgs) > 0 && !slices.ContainsFunc(a.cfg.Orgs, func(org string) bool { return strings.EqualFold(org, owner) }) {
		return adapters.Change{}, fmt.Errorf("%w: %s: %w", work.ErrInvalid, repo, ErrNotAllowed)
	}
	if a.cfg.Token == nil {
		return adapters.Change{}, fmt.Errorf("%w: no GitHub App is configured to read %s", adapters.ErrSourceUnavailable, repo)
	}
	token, err := a.cfg.Token(ctx, repo)
	if err != nil {
		return adapters.Change{}, fmt.Errorf("%w: a token to read %s's issues: %w. Check that the GitHub App is installed on it with Issues: read",
			adapters.ErrSourceUnavailable, repo, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(a.cfg.API, "/")+"/repos/"+repo+"/issues/"+number, nil)
	if err != nil {
		return adapters.Change{}, fmt.Errorf("%w: %w", adapters.ErrSourceUnavailable, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Github-Api-Version", "2022-11-28")
	client := a.cfg.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return adapters.Change{}, fmt.Errorf("%w: read %s#%s: %w", adapters.ErrSourceUnavailable, repo, number, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return adapters.Change{}, fmt.Errorf("%w: GitHub has no issue %s#%s, or the factory's GitHub App cannot see it", work.ErrInvalid, repo, number)
	case resp.StatusCode != http.StatusOK:
		return adapters.Change{}, fmt.Errorf("%w: read %s#%s: GitHub answered %s", adapters.ErrSourceUnavailable, repo, number, resp.Status)
	}
	var i issue
	if err := json.NewDecoder(resp.Body).Decode(&i); err != nil {
		return adapters.Change{}, fmt.Errorf("%w: decode %s#%s: %w", adapters.ErrSourceUnavailable, repo, number, err)
	}
	// The issue's own repository URL has the repository's canonical case,
	// which webhooks use too, so both name the same item.
	externalID := issueID(i)
	canonical, _, _ := strings.Cut(externalID, "#")
	return adapters.Change{
		Kind: adapters.Upsert, ExternalID: externalID, ExternalURL: i.HTMLURL,
		Title: i.Title, Body: i.Body, Repos: []string{canonical},
	}, nil
}
