// Package jira is the Jira Cloud input adapter (#8): it verifies Jira's
// webhook deliveries (X-Hub-Signature) and translates issue and issue-link
// events into adapters.Change values. An issue's external ID is its Jira key
// (such as "FAC-123").
//
// Only issues in configured Projects become factory work; deliveries for
// untracked projects or unmapped Jira statuses return an adapters.Ignore
// change with the project or status name, and each unknown status is logged
// once on the adapter instance. Parse reads the payload and headers and does
// not call Jira or touch the database. The package does not apply Changes or
// write anything back to Jira; it is the only package that knows Jira's
// payloads and headers.
package jira

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/work"
)

// Source is the adapter's source, and the source of the items it creates.
const Source = "jira"

// Repository sources supported by Config.RepoSource.
const (
	RepoSourceComponents  = "components"
	RepoSourceLabels      = "labels"
	RepoSourceCustomField = "custom_field"
)

// Default settings when fields in Config are left empty.
const (
	DefaultRepoSource    = RepoSourceComponents
	DefaultReadyStatus   = "Ready"
	DefaultReviewStatus  = "In Review"
	DefaultBlockedStatus = "Blocked"
	DefaultFlagField     = "customfield_10021"
)

// ErrBadSignature is returned when a delivery's X-Hub-Signature is missing or
// does not match the payload and the secret.
var ErrBadSignature = errors.New("webhook signature is missing or invalid")

// Config is how the Jira adapter is set up.
type Config struct {
	// Secret is the webhook's HMAC-SHA256 secret.
	Secret []byte
	// Projects are the tracked Jira project keys, matched without regard to
	// case. Deliveries for other projects are ignored.
	Projects []string
	// BaseURL is the Jira site base URL for issue browse links
	// (<BaseURL>/browse/<KEY>). Empty derives it from issue.self.
	BaseURL string
	// RepoSource says where target repositories are read from:
	// "components" (default), "labels", or "custom_field".
	RepoSource string
	// RepoField is the Jira custom field ID (such as "customfield_10050")
	// used when RepoSource is "custom_field".
	RepoField string
	// RepoPrefix, when set (such as "repo:"), selects only values with that
	// prefix and strips it.
	RepoPrefix string
	// DefaultOrg, when set, is prepended as "<org>/<name>" to repository
	// values that have no "/".
	DefaultOrg string
	// StatusMap overrides the default status mapping for named Jira
	// statuses (case-insensitive status name -> factory work state).
	StatusMap map[string]string
	// ReadyStatus is the Jira status name mapped to ready (default "Ready").
	ReadyStatus string
	// ReviewStatus is the Jira status name mapped to in_review (default "In Review").
	ReviewStatus string
	// BlockedStatus is the Jira status name mapped to blocked (default "Blocked").
	BlockedStatus string
	// FlagField is the Jira custom field ID for the Flagged / Impediment
	// field (default "customfield_10021").
	FlagField string
	// Logger receives a one-time warning for each unknown Jira status.
	// Nil uses slog.Default().
	Logger *slog.Logger
}

// Adapter is the Jira input adapter.
type Adapter struct {
	cfg       Config
	statusMap map[string]string
	logger    *slog.Logger

	mu              sync.Mutex
	unknownStatuses map[string]struct{}
}

// New returns the Jira adapter for cfg.
func New(cfg Config) *Adapter {
	cfg.Secret = slices.Clone(cfg.Secret)
	cfg.Projects = slices.Clone(cfg.Projects)
	cfg.RepoSource = cmp.Or(cfg.RepoSource, DefaultRepoSource)
	cfg.ReadyStatus = cmp.Or(cfg.ReadyStatus, DefaultReadyStatus)
	cfg.ReviewStatus = cmp.Or(cfg.ReviewStatus, DefaultReviewStatus)
	cfg.BlockedStatus = cmp.Or(cfg.BlockedStatus, DefaultBlockedStatus)
	cfg.FlagField = cmp.Or(cfg.FlagField, DefaultFlagField)

	normMap := make(map[string]string, len(cfg.StatusMap))
	for k, v := range cfg.StatusMap {
		normMap[strings.ToLower(strings.TrimSpace(k))] = v
	}
	cfg.StatusMap = nil

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Adapter{
		cfg:             cfg,
		statusMap:       normMap,
		logger:          logger,
		unknownStatuses: make(map[string]struct{}),
	}
}

// Source is "jira".
func (*Adapter) Source() string { return Source }

// ParseStatusMap parses a comma-separated list of "Status=state" overrides,
// checking that every target state is a valid factory work state.
func ParseStatusMap(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	validStates := work.States()
	out := make(map[string]string)
	for entry := range strings.SplitSeq(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, state, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("%q is not status=state (for example Triage=design)", entry)
		}
		name = strings.TrimSpace(name)
		state = strings.TrimSpace(state)
		if name == "" {
			return nil, fmt.Errorf("%q has an empty Jira status name", entry)
		}
		if !slices.Contains(validStates, state) {
			return nil, fmt.Errorf("%q names unknown state %q (want one of %s)", entry, state, strings.Join(validStates, ", "))
		}
		out[name] = state
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ValidateRepoSource checks that source is a supported RepoSource and that
// field is set when source is RepoSourceCustomField.
func ValidateRepoSource(source, field string) error {
	switch source {
	case "", RepoSourceComponents, RepoSourceLabels:
		return nil
	case RepoSourceCustomField:
		if strings.TrimSpace(field) == "" {
			return fmt.Errorf("repo source %q requires a custom field ID", RepoSourceCustomField)
		}
		return nil
	default:
		return fmt.Errorf("unknown repo source %q (want %s, %s or %s)", source, RepoSourceComponents, RepoSourceLabels, RepoSourceCustomField)
	}
}

// Verify checks X-Hub-Signature against body and the secret. An adapter with
// no secret accepts nothing.
func (a *Adapter) Verify(r *http.Request, body []byte) error {
	header := r.Header.Get("X-Hub-Signature")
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

// The parts of Jira's webhook payloads the adapter reads.
type (
	statusCategory struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	issueStatus struct {
		Name           string         `json:"name"`
		StatusCategory statusCategory `json:"statusCategory"`
	}
	named struct {
		Name string `json:"name"`
	}
	project struct {
		Key string `json:"key"`
	}
	issueFields struct {
		Summary     string          `json:"summary"`
		Description json.RawMessage `json:"description"`
		Project     project         `json:"project"`
		Status      issueStatus     `json:"status"`
		Resolution  *named          `json:"resolution"`
		Labels      []string        `json:"labels"`
		Components  []named         `json:"components"`
	}
	jiraIssue struct {
		Self   string          `json:"self"`
		Key    string          `json:"key"`
		Fields json.RawMessage `json:"fields"`
	}
	linkIssueRef struct {
		Key string `json:"key"`
	}
	issueLinkType struct {
		Name        string `json:"name"`
		Outward     string `json:"outward"`
		Inward      string `json:"inward"`
		OutwardName string `json:"outwardName"`
		InwardName  string `json:"inwardName"`
	}
	issueLink struct {
		SourceIssueKey      string        `json:"sourceIssueKey"`
		DestinationIssueKey string        `json:"destinationIssueKey"`
		InwardIssue         linkIssueRef  `json:"inwardIssue"`
		OutwardIssue        linkIssueRef  `json:"outwardIssue"`
		IssueLinkType       issueLinkType `json:"issueLinkType"`
	}
	payload struct {
		WebhookEvent string    `json:"webhookEvent"`
		Issue        jiraIssue `json:"issue"`
		IssueLink    issueLink `json:"issueLink"`
	}
)

// Parse returns X-Atlassian-Webhook-Identifier and the Changes the event asks
// for. An event the adapter does not map returns no Changes.
func (a *Adapter) Parse(r *http.Request, body []byte) (string, []adapters.Change, error) {
	id := r.Header.Get("X-Atlassian-Webhook-Identifier")
	if id == "" {
		return "", nil, errors.New("the delivery has no X-Atlassian-Webhook-Identifier header")
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		return id, nil, fmt.Errorf("the payload is %q: Jira webhooks must send application/json", mt)
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return id, nil, fmt.Errorf("decode the Jira payload: %w", err)
	}
	switch p.WebhookEvent {
	case "jira:issue_created":
		changes, err := a.issueEvent(p.Issue, true)
		return id, changes, err
	case "jira:issue_updated":
		changes, err := a.issueEvent(p.Issue, false)
		return id, changes, err
	case "jira:issue_deleted":
		changes, err := a.issueDeleted(p.Issue)
		return id, changes, err
	case "issuelink_created":
		return id, a.issueLink(p.IssueLink, adapters.AddDependency), nil
	case "issuelink_deleted":
		return id, a.issueLink(p.IssueLink, adapters.RemoveDependency), nil
	default:
		return id, nil, nil
	}
}

func (a *Adapter) issueEvent(iss jiraIssue, created bool) ([]adapters.Change, error) {
	if iss.Key == "" {
		return nil, errors.New("the Jira issue payload has no issue.key")
	}
	fields, rawFields, err := decodeFields(iss.Fields)
	if err != nil {
		return nil, fmt.Errorf("decode fields for %s: %w", iss.Key, err)
	}
	proj := cmp.Or(fields.Project.Key, projectFromKey(iss.Key))
	if !a.tracksProject(proj) {
		return []adapters.Change{{
			Kind: adapters.Ignore, ExternalID: iss.Key,
			Reason: fmt.Sprintf("Jira project %q is not tracked", proj),
		}}, nil
	}
	flagged := a.isFlagged(rawFields)
	state, reason, ok := a.mapStatus(fields.Status, fields.Resolution, flagged)
	if !ok {
		resName := ""
		if fields.Resolution != nil {
			resName = fields.Resolution.Name
		}
		a.logUnknownStatus(fields.Status.Name, resName)
		return []adapters.Change{{Kind: adapters.Ignore, ExternalID: iss.Key, Reason: reason}}, nil
	}
	to := adapters.Change{Kind: adapters.Transition, ExternalID: iss.Key, To: state, Reason: reason}
	upsert := adapters.Change{
		Kind:        adapters.Upsert,
		ExternalID:  iss.Key,
		ExternalURL: a.browseURL(iss.Self, iss.Key),
		Title:       fields.Summary,
		Body:        extractDescription(fields.Description),
		Repos:       a.extractRepos(fields, rawFields),
	}
	if created {
		if state == work.Ready {
			upsert.State = work.Ready
		} else {
			upsert.State = work.Design
		}
		if state == work.Design || state == work.Ready {
			return []adapters.Change{upsert}, nil
		}
		return []adapters.Change{upsert, to}, nil
	}
	if state == work.Design || state == work.Ready {
		upsert.State = state
		return []adapters.Change{upsert, to}, nil
	}
	return []adapters.Change{to}, nil
}

func (a *Adapter) issueDeleted(iss jiraIssue) ([]adapters.Change, error) {
	if iss.Key == "" {
		return nil, errors.New("the Jira issue_deleted payload has no issue.key")
	}
	fields, _, err := decodeFields(iss.Fields)
	if err != nil {
		return nil, fmt.Errorf("decode fields for %s: %w", iss.Key, err)
	}
	proj := cmp.Or(fields.Project.Key, projectFromKey(iss.Key))
	if !a.tracksProject(proj) {
		return []adapters.Change{{
			Kind: adapters.Ignore, ExternalID: iss.Key,
			Reason: fmt.Sprintf("Jira project %q is not tracked", proj),
		}}, nil
	}
	return []adapters.Change{{
		Kind: adapters.Transition, ExternalID: iss.Key, To: work.WontFix, Reason: "Jira issue deleted",
	}}, nil
}

// issueLink maps blocking issue links to AddDependency or RemoveDependency.
// In Jira's IssueLink model, sourceIssue (or inwardIssue in REST shape)
// performs the outward verb on destinationIssue (or outwardIssue), so for a
// "Blocks" link sourceIssue blocks destinationIssue.
func (a *Adapter) issueLink(link issueLink, kind string) []adapters.Change {
	outward := cmp.Or(link.IssueLinkType.OutwardName, link.IssueLinkType.Outward)
	inward := cmp.Or(link.IssueLinkType.InwardName, link.IssueLinkType.Inward)
	src := cmp.Or(link.SourceIssueKey, link.InwardIssue.Key)
	dst := cmp.Or(link.DestinationIssueKey, link.OutwardIssue.Key)

	var blocked, blocker string
	switch {
	case strings.EqualFold(outward, "blocks") || strings.EqualFold(inward, "is blocked by"):
		blocked, blocker = dst, src
	case strings.EqualFold(outward, "is blocked by") || strings.EqualFold(inward, "blocks"):
		blocked, blocker = src, dst
	default:
		return nil
	}
	if blocked == "" || blocker == "" {
		return []adapters.Change{{Kind: adapters.Ignore, Reason: "Jira issue link payload has no issue keys"}}
	}
	proj := projectFromKey(blocked)
	if !a.tracksProject(proj) {
		return []adapters.Change{{
			Kind: adapters.Ignore, ExternalID: blocked,
			Reason: fmt.Sprintf("Jira project %q is not tracked", proj),
		}}
	}
	return []adapters.Change{{Kind: kind, ExternalID: blocked, BlockedBy: blocker}}
}

func (a *Adapter) mapStatus(st issueStatus, res *named, flagged bool) (state, reason string, ok bool) {
	name := strings.TrimSpace(st.Name)
	if mapped, exists := a.statusMap[strings.ToLower(name)]; exists {
		return mapped, fmt.Sprintf("Jira status %q", name), true
	}
	if flagged {
		return work.Blocked, "Jira issue flagged", true
	}
	switch {
	case strings.EqualFold(name, a.cfg.BlockedStatus):
		return work.Blocked, fmt.Sprintf("Jira status %q", name), true
	case strings.EqualFold(name, a.cfg.ReadyStatus):
		return work.Ready, fmt.Sprintf("Jira status %q", name), true
	case strings.EqualFold(name, a.cfg.ReviewStatus):
		return work.InReview, fmt.Sprintf("Jira status %q", name), true
	}

	catKey := strings.ToLower(strings.TrimSpace(st.StatusCategory.Key))
	catName := strings.TrimSpace(st.StatusCategory.Name)
	switch {
	case catKey == "new" || strings.EqualFold(catName, "To Do"):
		return work.Design, fmt.Sprintf("Jira status %q", name), true
	case catKey == "indeterminate" || strings.EqualFold(catName, "In Progress"):
		return work.InProgress, fmt.Sprintf("Jira status %q", name), true
	case catKey == "done" || strings.EqualFold(catName, "Done"):
		resName := ""
		if res != nil {
			resName = strings.TrimSpace(res.Name)
		}
		switch strings.ToLower(resName) {
		case "done", "fixed":
			return work.Completed, fmt.Sprintf("Jira status %q (resolution %q)", name, resName), true
		case "won't do", "won't fix", "duplicate":
			return work.WontFix, fmt.Sprintf("Jira status %q (resolution %q)", name, resName), true
		case "":
			return "", fmt.Sprintf("unknown Jira status %q with no resolution", name), false
		default:
			return "", fmt.Sprintf("unknown Jira status %q with resolution %q", name, resName), false
		}
	default:
		if name == "" {
			return "", "Jira issue has no status", false
		}
		return "", fmt.Sprintf("unknown Jira status %q", name), false
	}
}

func (a *Adapter) logUnknownStatus(status, resolution string) {
	key := strings.ToLower(strings.TrimSpace(status)) + "|" + strings.ToLower(strings.TrimSpace(resolution))
	a.mu.Lock()
	_, seen := a.unknownStatuses[key]
	if !seen {
		a.unknownStatuses[key] = struct{}{}
	}
	a.mu.Unlock()
	if !seen {
		a.logger.Warn("ignoring Jira event with unmapped status", "status", status, "resolution", resolution)
	}
}

func (a *Adapter) tracksProject(proj string) bool {
	if proj == "" {
		return false
	}
	return slices.ContainsFunc(a.cfg.Projects, func(p string) bool { return strings.EqualFold(p, proj) })
}

func (a *Adapter) browseURL(selfURL, key string) string {
	if base := strings.TrimRight(a.cfg.BaseURL, "/"); base != "" {
		return base + "/browse/" + key
	}
	u, err := url.Parse(selfURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	prefix := ""
	if idx := strings.Index(u.Path, "/rest/"); idx > 0 {
		prefix = u.Path[:idx]
	}
	return u.Scheme + "://" + u.Host + prefix + "/browse/" + key
}

func (a *Adapter) isFlagged(rawFields map[string]json.RawMessage) bool {
	if a.cfg.FlagField == "" {
		return false
	}
	raw, ok := rawFields[a.cfg.FlagField]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		return len(arr) > 0
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s) != ""
	}
	return false
}

func (a *Adapter) extractRepos(fields issueFields, rawFields map[string]json.RawMessage) []string {
	var rawVals []string
	switch a.cfg.RepoSource {
	case RepoSourceLabels:
		rawVals = fields.Labels
	case RepoSourceCustomField:
		rawVals = extractCustomFieldStrings(rawFields[a.cfg.RepoField])
	default:
		rawVals = make([]string, 0, len(fields.Components))
		for _, c := range fields.Components {
			rawVals = append(rawVals, c.Name)
		}
	}
	var repos []string
	for _, v := range rawVals {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if a.cfg.RepoPrefix != "" {
			if !strings.HasPrefix(v, a.cfg.RepoPrefix) {
				continue
			}
			v = strings.TrimSpace(strings.TrimPrefix(v, a.cfg.RepoPrefix))
			if v == "" {
				continue
			}
		}
		if !strings.Contains(v, "/") && a.cfg.DefaultOrg != "" {
			v = strings.TrimRight(a.cfg.DefaultOrg, "/") + "/" + v
		}
		if !slices.Contains(repos, v) {
			repos = append(repos, v)
		}
	}
	return repos
}

func extractCustomFieldStrings(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}
	}
	var ss []string
	if json.Unmarshal(raw, &ss) == nil {
		return ss
	}
	type option struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	}
	var single option
	if json.Unmarshal(raw, &single) == nil {
		if v := cmp.Or(single.Value, single.Name); v != "" {
			return []string{v}
		}
	}
	var opts []option
	if json.Unmarshal(raw, &opts) == nil {
		out := make([]string, 0, len(opts))
		for _, o := range opts {
			if v := cmp.Or(o.Value, o.Name); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	return nil
}

func decodeFields(raw json.RawMessage) (issueFields, map[string]json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return issueFields{}, nil, nil
	}
	var f issueFields
	if err := json.Unmarshal(raw, &f); err != nil {
		return issueFields{}, nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return issueFields{}, nil, err
	}
	return f, m, nil
}

func projectFromKey(key string) string {
	proj, _, ok := strings.Cut(key, "-")
	if !ok {
		return ""
	}
	return proj
}

type adfNode struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Attrs struct {
		Text string `json:"text"`
		URL  string `json:"url"`
	} `json:"attrs"`
	Content []adfNode `json:"content"`
}

// extractDescription reads either a plain-text v2 description or an Atlassian
// Document Format (v3) JSON document.
func extractDescription(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var doc adfNode
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(renderADF(doc))
}

func renderADF(n adfNode) string {
	switch n.Type {
	case "text":
		return n.Text
	case "hardBreak":
		return "\n"
	case "inlineCard":
		return n.Attrs.URL
	case "mention", "emoji", "status":
		return n.Attrs.Text
	}
	if len(n.Content) == 0 {
		return ""
	}
	switch n.Type {
	case "doc", "blockquote", "panel", "bulletList", "orderedList", "table", "tableCell", "tableHeader":
		parts := make([]string, 0, len(n.Content))
		for _, child := range n.Content {
			if text := strings.TrimSpace(renderADF(child)); text != "" {
				parts = append(parts, text)
			}
		}
		sep := "\n\n"
		if n.Type == "bulletList" || n.Type == "orderedList" || n.Type == "table" {
			sep = "\n"
		}
		return strings.Join(parts, sep)
	default:
		var b strings.Builder
		for _, child := range n.Content {
			b.WriteString(renderADF(child))
		}
		return b.String()
	}
}
