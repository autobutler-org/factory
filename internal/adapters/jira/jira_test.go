package jira_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/jira"
	"github.com/autobutler-org/factory/internal/work"
)

var secret = []byte("jira-webhook-secret")

func newAdapter(overrides ...func(*jira.Config)) *jira.Adapter {
	cfg := jira.Config{
		Secret:   secret,
		Projects: []string{"FAC"},
		Logger:   slog.New(slog.DiscardHandler),
	}
	for _, fn := range overrides {
		fn(&cfg)
	}
	return jira.New(cfg)
}

func sign(body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func delivery(t *testing.T, file string) (*http.Request, []byte) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Atlassian-Webhook-Identifier", "jira-delivery-1")
	r.Header.Set("X-Hub-Signature", sign(body))
	return r, body
}

func TestVerify(t *testing.T) {
	body := []byte(`{"webhookEvent":"jira:issue_created"}`)
	tests := []struct {
		name   string
		header string
		ok     bool
	}{
		{"valid", sign(body), true},
		{"missing", "", false},
		{"no prefix", sign(body)[len("sha256="):], false},
		{"sha1", "sha1=" + sign(body)[len("sha256="):], false},
		{"not hex", "sha256=zz", false},
		{"other body", sign([]byte("{}")), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
			r.Header.Set("X-Hub-Signature", tc.header)
			err := newAdapter().Verify(r, body)
			if (err == nil) != tc.ok {
				t.Fatalf("Verify = %v, want ok %v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, jira.ErrBadSignature) {
				t.Errorf("err = %v, want ErrBadSignature", err)
			}
		})
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
	r.Header.Set("X-Hub-Signature", sign(body))
	if err := jira.New(jira.Config{Projects: []string{"FAC"}}).Verify(r, body); err == nil {
		t.Error("an adapter without a secret accepted a delivery")
	}
}

const (
	issueKey = "FAC-123"
	issueURL = "https://autobutler.atlassian.net/browse/FAC-123"
)

func TestParse(t *testing.T) {
	upsert := func(key, url, title, body, state string) adapters.Change {
		return adapters.Change{
			Kind: adapters.Upsert, ExternalID: key, ExternalURL: url,
			Title: title, Body: body, Repos: []string{"autobutler-org/quark"}, State: state,
		}
	}
	to := func(key, state, reason string) adapters.Change {
		return adapters.Change{Kind: adapters.Transition, ExternalID: key, To: state, Reason: reason}
	}
	ignore := func(key, reason string) adapters.Change {
		return adapters.Change{Kind: adapters.Ignore, ExternalID: key, Reason: reason}
	}

	tests := []struct {
		row  string
		file string
		want []adapters.Change
	}{
		{
			"issue created in To Do",
			"issue_created_todo.json",
			[]adapters.Change{upsert(issueKey, issueURL, "Add null check to importer", "The importer panics on nil input.", work.Design)},
		},
		{
			"issue created in Ready with ADF description",
			"issue_created_ready_adf.json",
			[]adapters.Change{upsert(
				"FAC-124",
				"https://autobutler.atlassian.net/browse/FAC-124",
				"Fix flaky retry test",
				"See retry_test.go\n\nWait on a channel instead of sleeping.",
				work.Ready,
			)},
		},
		{
			"issue created in Blocked",
			"issue_created_blocked.json",
			[]adapters.Change{
				upsert("FAC-125", "https://autobutler.atlassian.net/browse/FAC-125", "Waiting on vendor API", "Blocked until credentials arrive.", work.Design),
				to("FAC-125", work.Blocked, `Jira status "Blocked"`),
			},
		},
		{
			"issue updated to Ready",
			"issue_updated_ready.json",
			[]adapters.Change{
				upsert(issueKey, issueURL, "Add null check to importer", "The importer panics on nil input.", work.Ready),
				to(issueKey, work.Ready, `Jira status "Ready"`),
			},
		},
		{
			"issue updated to In Progress category",
			"issue_updated_in_progress.json",
			[]adapters.Change{to(issueKey, work.InProgress, `Jira status "In Development"`)},
		},
		{
			"issue updated to In Review",
			"issue_updated_in_review.json",
			[]adapters.Change{to(issueKey, work.InReview, `Jira status "In Review"`)},
		},
		{
			"issue updated to Blocked status",
			"issue_updated_blocked_status.json",
			[]adapters.Change{to(issueKey, work.Blocked, `Jira status "Blocked"`)},
		},
		{
			"issue flagged with impediment",
			"issue_updated_flagged.json",
			[]adapters.Change{to(issueKey, work.Blocked, "Jira issue flagged")},
		},
		{
			"issue done with resolution Done",
			"issue_updated_done_done.json",
			[]adapters.Change{to(issueKey, work.Completed, `Jira status "Done" (resolution "Done")`)},
		},
		{
			"issue done with resolution Fixed",
			"issue_updated_done_fixed.json",
			[]adapters.Change{to(issueKey, work.Completed, `Jira status "Done" (resolution "Fixed")`)},
		},
		{
			"issue done with resolution Won't Do",
			"issue_updated_done_wont_do.json",
			[]adapters.Change{to(issueKey, work.WontFix, `Jira status "Done" (resolution "Won't Do")`)},
		},
		{
			"issue closed with resolution Won't Fix",
			"issue_updated_done_wont_fix.json",
			[]adapters.Change{to(issueKey, work.WontFix, `Jira status "Closed" (resolution "Won't Fix")`)},
		},
		{
			"issue closed with resolution Duplicate",
			"issue_updated_done_duplicate.json",
			[]adapters.Change{to(issueKey, work.WontFix, `Jira status "Closed" (resolution "Duplicate")`)},
		},
		{
			"issue closed with unknown resolution",
			"issue_updated_done_unknown_resolution.json",
			[]adapters.Change{ignore(issueKey, `unknown Jira status "Closed" with resolution "Cannot Reproduce"`)},
		},
		{
			"issue done with no resolution",
			"issue_updated_done_no_resolution.json",
			[]adapters.Change{ignore(issueKey, `unknown Jira status "Done" with no resolution`)},
		},
		{
			"issue with unknown status",
			"issue_updated_unknown_status.json",
			[]adapters.Change{ignore(issueKey, `unknown Jira status "QA Holding"`)},
		},
		{
			"issue in untracked project",
			"issue_updated_untracked_project.json",
			[]adapters.Change{ignore("OTHER-42", `Jira project "OTHER" is not tracked`)},
		},
		{
			"issue deleted",
			"issue_deleted.json",
			[]adapters.Change{to(issueKey, work.WontFix, "Jira issue deleted")},
		},
		{
			"issue link created blocks",
			"issuelink_created_blocks.json",
			[]adapters.Change{{Kind: adapters.AddDependency, ExternalID: issueKey, BlockedBy: "FAC-10"}},
		},
		{
			"issue link deleted blocks",
			"issuelink_deleted_blocks.json",
			[]adapters.Change{{Kind: adapters.RemoveDependency, ExternalID: issueKey, BlockedBy: "FAC-10"}},
		},
		{
			"issue link created nested",
			"issuelink_created_nested.json",
			[]adapters.Change{{Kind: adapters.AddDependency, ExternalID: issueKey, BlockedBy: "FAC-10"}},
		},
		{
			"issue link created relates",
			"issuelink_created_relates.json",
			nil,
		},
		{
			"issue link created IDs only",
			"issuelink_created_ids_only.json",
			[]adapters.Change{ignore("", "Jira issue link payload has no issue keys")},
		},
		{
			"issue link created untracked project",
			"issuelink_created_untracked.json",
			[]adapters.Change{ignore("OTHER-9", `Jira project "OTHER" is not tracked`)},
		},
		{
			"unmapped webhook event",
			"comment_created.json",
			nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.row, func(t *testing.T) {
			r, body := delivery(t, tc.file)
			a := newAdapter()
			if err := a.Verify(r, body); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			id, changes, err := a.Parse(r, body)
			if err != nil {
				t.Fatal(err)
			}
			if id != "jira-delivery-1" {
				t.Errorf("delivery ID = %q, want jira-delivery-1", id)
			}
			if !reflect.DeepEqual(changes, tc.want) {
				t.Errorf("changes:\n got %+v\nwant %+v", changes, tc.want)
			}
		})
	}
}

func TestConfigOverrides(t *testing.T) {
	t.Run("explicit status map overrides unknown status and base URL", func(t *testing.T) {
		a := newAdapter(func(c *jira.Config) {
			c.BaseURL = "https://jira.example.com"
			c.StatusMap = map[string]string{"qa holding": work.InReview}
		})
		r, body := delivery(t, "issue_updated_unknown_status.json")
		_, changes, err := a.Parse(r, body)
		if err != nil {
			t.Fatal(err)
		}
		want := []adapters.Change{{Kind: adapters.Transition, ExternalID: issueKey, To: work.InReview, Reason: `Jira status "QA Holding"`}}
		if !reflect.DeepEqual(changes, want) {
			t.Errorf("changes = %+v, want %+v", changes, want)
		}

		r2, body2 := delivery(t, "issue_created_todo.json")
		_, changes2, err := a.Parse(r2, body2)
		if err != nil {
			t.Fatal(err)
		}
		if len(changes2) != 1 || changes2[0].ExternalURL != "https://jira.example.com/browse/FAC-123" {
			t.Errorf("ExternalURL = %+v, want https://jira.example.com/browse/FAC-123", changes2)
		}
	})

	t.Run("custom status names and case-insensitive projects", func(t *testing.T) {
		a := newAdapter(func(c *jira.Config) {
			c.Projects = []string{"fac"}
			c.ReviewStatus = "In Development"
		})
		r, body := delivery(t, "issue_updated_in_progress.json")
		_, changes, err := a.Parse(r, body)
		if err != nil {
			t.Fatal(err)
		}
		want := []adapters.Change{{Kind: adapters.Transition, ExternalID: issueKey, To: work.InReview, Reason: `Jira status "In Development"`}}
		if !reflect.DeepEqual(changes, want) {
			t.Errorf("changes = %+v, want %+v", changes, want)
		}
	})
}

func TestRepoExtraction(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*jira.Config)
		wantRepos []string
	}{
		{
			"components default",
			func(*jira.Config) {},
			[]string{"quark", "repo:infra"},
		},
		{
			"components with prefix and default org",
			func(c *jira.Config) {
				c.RepoSource = jira.RepoSourceComponents
				c.RepoPrefix = "repo:"
				c.DefaultOrg = "autobutler-org"
			},
			[]string{"autobutler-org/infra"},
		},
		{
			"labels with prefix and default org",
			func(c *jira.Config) {
				c.RepoSource = jira.RepoSourceLabels
				c.RepoPrefix = "repo:"
				c.DefaultOrg = "autobutler-org"
			},
			[]string{"autobutler-org/quark", "other-org/app"},
		},
		{
			"custom field array of objects with default org",
			func(c *jira.Config) {
				c.RepoSource = jira.RepoSourceCustomField
				c.RepoField = "customfield_10050"
				c.DefaultOrg = "autobutler-org"
			},
			[]string{"autobutler-org/quark", "other-org/app"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdapter(tc.configure)
			r, body := delivery(t, "issue_updated_repos.json")
			_, changes, err := a.Parse(r, body)
			if err != nil {
				t.Fatal(err)
			}
			if len(changes) == 0 || changes[0].Kind != adapters.Upsert {
				t.Fatalf("changes = %+v, want leading Upsert", changes)
			}
			if !reflect.DeepEqual(changes[0].Repos, tc.wantRepos) {
				t.Errorf("Repos = %v, want %v", changes[0].Repos, tc.wantRepos)
			}
		})
	}
}

type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.records)
}

func TestUnknownStatusLoggedOnce(t *testing.T) {
	ch := &captureHandler{}
	a := newAdapter(func(c *jira.Config) {
		c.Logger = slog.New(ch)
	})
	r1, b1 := delivery(t, "issue_updated_unknown_status.json")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, changes, err := a.Parse(r1, b1)
			if err != nil {
				t.Errorf("Parse: %v", err)
			}
			if len(changes) != 1 || changes[0].Kind != adapters.Ignore || !strings.Contains(changes[0].Reason, "QA Holding") {
				t.Errorf("changes = %+v, want Ignore naming QA Holding", changes)
			}
		}()
	}
	wg.Wait()
	if got := ch.count(); got != 1 {
		t.Fatalf("logged %d warnings for repeated unknown status, want 1", got)
	}

	r2, b2 := delivery(t, "issue_updated_done_unknown_resolution.json")
	if _, _, err := a.Parse(r2, b2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Parse(r2, b2); err != nil {
		t.Fatal(err)
	}
	if got := ch.count(); got != 2 {
		t.Fatalf("logged %d warnings after second distinct unknown status, want 2", got)
	}
}

func TestParseRejects(t *testing.T) {
	t.Run("no delivery ID", func(t *testing.T) {
		r, body := delivery(t, "issue_created_todo.json")
		r.Header.Del("X-Atlassian-Webhook-Identifier")
		if id, _, err := newAdapter().Parse(r, body); id != "" || err == nil {
			t.Fatalf("Parse = %q, %v; want no ID and an error", id, err)
		}
	})
	t.Run("non-JSON content type", func(t *testing.T) {
		r, body := delivery(t, "issue_created_todo.json")
		r.Header.Set("Content-Type", "text/plain")
		if id, _, err := newAdapter().Parse(r, body); id == "" || err == nil {
			t.Fatalf("Parse = %q, %v; want delivery ID and an error", id, err)
		}
	})
	t.Run("malformed JSON", func(t *testing.T) {
		r, _ := delivery(t, "issue_created_todo.json")
		if id, _, err := newAdapter().Parse(r, []byte("{bad")); id == "" || err == nil {
			t.Fatalf("Parse = %q, %v; want delivery ID and an error", id, err)
		}
	})
	t.Run("issue event without key", func(t *testing.T) {
		r, _ := delivery(t, "issue_created_todo.json")
		body := []byte(`{"webhookEvent":"jira:issue_created","issue":{"fields":{"summary":"no key"}}}`)
		if id, _, err := newAdapter().Parse(r, body); id == "" || err == nil {
			t.Fatalf("Parse = %q, %v; want delivery ID and an error", id, err)
		}
	})
}

func TestParseStatusMap(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    map[string]string
		wantErr bool
	}{
		{"empty", "", nil, false},
		{"valid pairs", "Triage=design, QA = in_review , Held = blocked", map[string]string{"Triage": work.Design, "QA": work.InReview, "Held": work.Blocked}, false},
		{"missing equals", "Triage", nil, true},
		{"empty status", "=ready", nil, true},
		{"unknown state", "Triage=shipped", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jira.ParseStatusMap(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseStatusMap(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseStatusMap(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestValidateRepoSource(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		field   string
		wantErr bool
	}{
		{"empty default", "", "", false},
		{"components", jira.RepoSourceComponents, "", false},
		{"labels", jira.RepoSourceLabels, "", false},
		{"custom field with id", jira.RepoSourceCustomField, "customfield_10050", false},
		{"custom field missing id", jira.RepoSourceCustomField, "", true},
		{"unknown source", "priority", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := jira.ValidateRepoSource(tc.source, tc.field)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateRepoSource(%q, %q) = %v, wantErr %v", tc.source, tc.field, err, tc.wantErr)
			}
		})
	}
}

func TestEdgeCases(t *testing.T) {
	t.Run("custom field as single string and context path self URL", func(t *testing.T) {
		a := newAdapter(func(c *jira.Config) {
			c.RepoSource = jira.RepoSourceCustomField
			c.RepoField = "customfield_10050"
			c.DefaultOrg = "autobutler-org"
		})
		body := []byte(`{
			"webhookEvent": "jira:issue_created",
			"issue": {
				"key": "FAC-9",
				"self": "https://jira.example.com/jira/rest/api/2/issue/10009",
				"fields": {
					"summary": "Self-hosted Jira",
					"project": {"key": "FAC"},
					"status": {"name": "To Do", "statusCategory": {"key": "new", "name": "To Do"}},
					"customfield_10050": "quark"
				}
			}
		}`)
		r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Atlassian-Webhook-Identifier", "edge-1")
		_, changes, err := a.Parse(r, body)
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 || changes[0].ExternalURL != "https://jira.example.com/jira/browse/FAC-9" || !reflect.DeepEqual(changes[0].Repos, []string{"autobutler-org/quark"}) {
			t.Errorf("changes = %+v, want browse URL with /jira context path and repo autobutler-org/quark", changes)
		}
	})

	t.Run("issue deleted in untracked project", func(t *testing.T) {
		body := []byte(`{"webhookEvent":"jira:issue_deleted","issue":{"key":"OTHER-7","fields":{"project":{"key":"OTHER"}}}}`)
		r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Atlassian-Webhook-Identifier", "edge-2")
		_, changes, err := newAdapter().Parse(r, body)
		if err != nil {
			t.Fatal(err)
		}
		want := []adapters.Change{{Kind: adapters.Ignore, ExternalID: "OTHER-7", Reason: `Jira project "OTHER" is not tracked`}}
		if !reflect.DeepEqual(changes, want) {
			t.Errorf("changes = %+v, want %+v", changes, want)
		}
	})
}
