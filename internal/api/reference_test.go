package api_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/codehost/fakegh"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
)

const (
	ghSecret = "gh-secret"
	ghRepo   = "autobutler-org/quark"
	issueURL = "https://github.com/autobutler-org/quark/issues/123"
)

// newGitHubServer serves the API with the GitHub adapter taking webhooks
// and resolving references against fakegh, which has issue 123.
func newGitHubServer(t *testing.T) *client {
	t.Helper()
	gh := fakegh.New(t, ghRepo, "ghs_issues")
	gh.SeedIssue(fakegh.Issue{Number: 123, Title: "add null check to the importer", Body: "it panics on empty rows"})
	a := github.New(github.Config{
		Secret: []byte(ghSecret), Orgs: []string{"autobutler-org"}, LabelPrefix: "factory:", API: gh.URL,
		Token: func(context.Context, string) (string, error) { return "ghs_issues", nil },
	})
	srv := httptest.NewServer(api.New(api.Config{
		Work: work.New(dbtest.NewDB(t)), Ready: func(context.Context) error { return nil }, Token: token,
		Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{a}, Resolvers: []adapters.Resolver{a},
		RepoOwners: []string{"autobutler-org"},
	}))
	t.Cleanup(srv.Close)
	return &client{t: t, srv: srv}
}

// labelIssue delivers GitHub's webhook for issue 123 labeled factory:ready.
func (c *client) labelIssue(delivery string) string {
	c.t.Helper()
	body := fmt.Sprintf(`{"action": "labeled", "label": {"name": "factory:ready"},
		"repository": {"full_name": %q, "owner": {"login": "autobutler-org"}},
		"issue": {"number": 123, "title": "add null check to the importer", "body": "from the webhook", "html_url": %q,
			"labels": [{"name": "factory:ready"}]}}`, ghRepo, issueURL)
	mac := hmac.New(sha256.New, []byte(ghSecret))
	mac.Write([]byte(body))
	var answer struct{ Result, Reason string }
	resp := c.do(http.MethodPost, "/webhooks/github", body, &answer,
		"Content-Type", "application/json", "X-GitHub-Event", "issues", "X-GitHub-Delivery", delivery,
		"X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("webhook: %d %+v", resp.StatusCode, answer)
	}
	return answer.Result
}

func (c *client) items() []item {
	c.t.Helper()
	var list struct {
		Items []item `json:"items"`
	}
	c.do(http.MethodGet, "/api/v1/work", "", &list)
	return list.Items
}

func TestEnqueueByReference(t *testing.T) {
	c := newGitHubServer(t)
	var got struct {
		Item struct {
			item
			Source      string `json:"source"`
			ExternalID  string `json:"external_id"`
			ExternalURL string `json:"external_url"`
			Body        string `json:"body"`
		} `json:"item"`
		Created bool `json:"created"`
	}
	resp := c.do(http.MethodPost, "/api/v1/work", `{"ref": "`+issueURL+`", "state": "design", "priority": 3}`, &got)
	i := got.Item
	if resp.StatusCode != http.StatusCreated || i.Source != "github" || i.ExternalID != "autobutler-org/quark#123" || i.ExternalURL != issueURL ||
		i.Title != "add null check to the importer" || i.Body != "it panics on empty rows" || strings.Join(i.Repos, ",") != ghRepo ||
		i.State != work.Design || i.Priority != 3 {
		t.Fatalf("by reference: %d %+v, want 201 with the issue's title, body, repo and URL in design", resp.StatusCode, got)
	}
	// Again, by value under the same identity: the same item.
	again := c.enqueue(`{"source": "github", "external_id": "autobutler-org/quark#123", "title": "add null check to the importer", "body": "it panics on empty rows"}`)
	if again.Created || again.Item.ID != i.ID {
		t.Errorf("by value after by reference: %+v, want item %s", again, i.ID)
	}

	tests := []struct {
		name, body string
		status     int
		message    string
	}{
		{name: "unknown form", body: `{"ref": "https://jira.example.com/browse/ABC-1"}`, status: http.StatusUnprocessableEntity, message: "https://github.com/OWNER/REPO/issues/NUMBER"},
		{name: "no such issue", body: `{"ref": "https://github.com/autobutler-org/quark/issues/9"}`, status: http.StatusUnprocessableEntity, message: "no issue"},
		{name: "ref with a title", body: `{"ref": "` + issueURL + `", "title": "mine"}`, status: http.StatusUnprocessableEntity, message: "title"},
		{name: "outside the allowlist", body: `{"ref": "https://github.com/elsewhere/quark/issues/1"}`, status: http.StatusUnprocessableEntity, message: "elsewhere/quark"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e apiError
			resp := c.do(http.MethodPost, "/api/v1/work", tt.body, &e)
			if resp.StatusCode != tt.status || !strings.Contains(e.Error.Message, tt.message) {
				t.Errorf("%d %+v, want %d with %q", resp.StatusCode, e, tt.status, tt.message)
			}
		})
	}

	var a batchAnswer
	c.do(http.MethodPost, "/api/v1/work:batch", `{"items": [{"ref": "`+issueURL+`"}, {"ref": "nope"}]}`, &a)
	if len(a.Results) != 2 || a.Results[0].Status != http.StatusOK || a.Results[0].Item.ID != i.ID || a.Results[1].Status != http.StatusUnprocessableEntity {
		t.Errorf("batch by reference: %+v, want the existing item and a 422", a.Results)
	}
}

func TestEnqueueByReferenceWithoutResolvers(t *testing.T) {
	c, _ := newEnqueueServer(t)
	var e apiError
	resp := c.do(http.MethodPost, "/api/v1/work", `{"ref": "`+issueURL+`"}`, &e)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(e.Error.Message, "--github-app-id") {
		t.Errorf("%d %+v, want 422 saying how to turn references on", resp.StatusCode, e)
	}
}

// TestWebhookAndEnqueueShareOneItem enqueues a GitHub issue through the API
// and delivers its webhook, in both orders: one item each time.
func TestWebhookAndEnqueueShareOneItem(t *testing.T) {
	byValue := `{"source": "github", "external_id": "autobutler-org/quark#123", "external_url": "` + issueURL + `",
		"title": "add null check to the importer", "repos": ["autobutler-org/quark"]}`
	t.Run("enqueue, then webhook", func(t *testing.T) {
		c := newGitHubServer(t)
		first := c.enqueue(byValue)
		if result := c.labelIssue("d1"); result != work.InboundApplied {
			t.Errorf("webhook: %s, want applied (the body is refreshed)", result)
		}
		if items := c.items(); len(items) != 1 || items[0].ID != first.Item.ID {
			t.Errorf("items %+v, want only %s", items, first.Item.ID)
		}
	})
	t.Run("webhook, then enqueue", func(t *testing.T) {
		c := newGitHubServer(t)
		c.labelIssue("d1")
		again := c.enqueue(byValue)
		if again.Created {
			t.Errorf("enqueue after the webhook created an item: %+v", again)
		}
		if items := c.items(); len(items) != 1 || items[0].ID != again.Item.ID {
			t.Errorf("items %+v, want only %s", items, again.Item.ID)
		}
	})
	t.Run("by reference, then webhook", func(t *testing.T) {
		c := newGitHubServer(t)
		first := c.enqueue(`{"ref": "` + issueURL + `"}`)
		c.labelIssue("d1")
		if items := c.items(); len(items) != 1 || items[0].ID != first.Item.ID {
			t.Errorf("items %+v, want only %s", items, first.Item.ID)
		}
	})
}

func TestEnqueueByReferenceEnforcesTokenLimits(t *testing.T) {
	c := newGitHubServer(t)
	wrongSource := c.createToken(`{"name":"jira-only","role":"operator","sources":["jira"]}`)
	wrongRepo := c.createToken(`{"name":"factory-only","role":"operator","repos":["autobutler-org/factory"]}`)
	matching := c.createToken(`{"name":"quark-gh","role":"operator","sources":["github"],"repos":["autobutler-org/quark"]}`)

	var e apiError
	if resp := c.as(wrongSource.Token, http.MethodPost, "/api/v1/work", `{"ref":"`+issueURL+`"}`, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "forbidden" {
		t.Errorf("wrong source ref: %d %+v, want 403 forbidden", resp.StatusCode, e.Error)
	}
	e = apiError{}
	if resp := c.as(wrongRepo.Token, http.MethodPost, "/api/v1/work", `{"ref":"`+issueURL+`"}`, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "forbidden" {
		t.Errorf("wrong repo ref: %d %+v, want 403 forbidden", resp.StatusCode, e.Error)
	}
	if resp := c.as(matching.Token, http.MethodPost, "/api/v1/work", `{"ref":"`+issueURL+`"}`, nil); resp.StatusCode != http.StatusCreated {
		t.Errorf("matching token ref: %d, want 201", resp.StatusCode)
	}
}
