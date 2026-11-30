package github_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/work"
)

var secret = []byte("webhook-secret")

func newAdapter() github.Adapter {
	return github.New(github.Config{Secret: secret, Orgs: []string{"codertocat"}, LabelPrefix: "factory:"})
}

func sign(body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func delivery(t *testing.T, event, file string) (*http.Request, []byte) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Github-Event", event)
	r.Header.Set("X-Github-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	r.Header.Set("X-Hub-Signature-256", sign(body))
	return r, body
}

func TestVerify(t *testing.T) {
	body := []byte(`{"zen": "Keep it logically awesome."}`)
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
			r := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
			r.Header.Set("X-Hub-Signature-256", tc.header)
			err := newAdapter().Verify(r, body)
			if (err == nil) != tc.ok {
				t.Fatalf("Verify = %v, want ok %v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, github.ErrBadSignature) {
				t.Errorf("err = %v, want ErrBadSignature", err)
			}
		})
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
	r.Header.Set("X-Hub-Signature-256", sign(body))
	if err := github.New(github.Config{Orgs: []string{"codertocat"}}).Verify(r, body); err == nil {
		t.Error("an adapter without a secret accepted a delivery")
	}
}

const (
	issue = "Codertocat/Hello-World#1"
	pull  = "https://github.com/Codertocat/Hello-World/pull/2"
)

func TestParse(t *testing.T) {
	upsert := func(state string) adapters.Change {
		return adapters.Change{
			Kind: adapters.Upsert, ExternalID: issue, ExternalURL: "https://github.com/Codertocat/Hello-World/issues/1",
			Title: "Spelling error in the README file", Body: "It looks like you accidentally spelled 'commit' with two 't's.",
			Repos: []string{"Codertocat/Hello-World"}, State: state,
		}
	}
	to := func(state, reason string) adapters.Change {
		return adapters.Change{Kind: adapters.Transition, ExternalID: issue, To: state, Reason: reason}
	}
	opened := adapters.Pull{
		Repo: "Codertocat/Hello-World", URL: pull, Branch: "changes", SHA: "ec26c3e57ca3a959ca5aad62de7213c562f8c821", Status: work.OutputOpen,
	}
	merged, closed := opened, opened
	mergedAt := time.Date(2019, 5, 15, 15, 20, 56, 0, time.UTC)
	merged.Status, merged.MergedAt, closed.Status = work.OutputMerged, &mergedAt, work.OutputClosed
	edited := upsert(work.Ready)
	edited.Title, edited.Body = "Spelling error in the README", "It looks like you accidentally spelled 'commit' with two 't's."
	link := adapters.Change{ExternalID: issue, BlockedBy: "Codertocat/Hello-World#3"}
	parse := func(v string) time.Time {
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	deployStarted := parse("2021-02-18T08:22:48Z")
	deployment := func(env, status, finished string) []adapters.Change {
		return []adapters.Change{{Kind: adapters.Deployment, Deploy: adapters.Deploy{
			Repo: "Codertocat/Hello-World", Environment: env, SHA: "a10867b14bb761a232cd80139fbd4c0d33264240", Status: status,
			StartedAt: &deployStarted, FinishedAt: parse(finished), ExternalID: "326191728", URL: "https://github.com/Codertocat/Hello-World/actions/runs/1",
		}}}
	}
	revertPull := adapters.Pull{
		Repo: "Codertocat/Hello-World", URL: "https://github.com/Codertocat/Hello-World/pull/3", Branch: "revert-2-changes",
		SHA: "ec26c3e57ca3a959ca5aad62de7213c562f8c821", Status: work.OutputMerged, MergedAt: ptr(parse("2019-05-16T10:00:00Z")),
	}
	added, removed := link, link
	added.Kind, removed.Kind = adapters.AddDependency, adapters.RemoveDependency

	tests := []struct {
		row   string
		event string
		file  string
		want  []adapters.Change
	}{
		{"labeled factory:design", "issues", "issues_labeled_design.json", []adapters.Change{upsert(work.Design), to(work.Design, "labeled factory:design")}},
		{"labeled factory:ready", "issues", "issues_labeled_ready.json", []adapters.Change{upsert(work.Ready), to(work.Ready, "labeled factory:ready")}},
		{"labeled factory:blocked", "issues", "issues_labeled_blocked.json", []adapters.Change{to(work.Blocked, "labeled factory:blocked")}},
		{"unlabeled factory:blocked, ready", "issues", "issues_unlabeled_blocked.json", []adapters.Change{to(work.Ready, "unlabeled factory:blocked")}},
		{"unlabeled factory:blocked, no state label", "issues", "issues_unlabeled_blocked_no_state.json", []adapters.Change{to(work.Design, "unlabeled factory:blocked")}},
		{"labeled with another label", "issues", "issues_labeled_other.json", nil},
		{"edited", "issues", "issues_edited.json", []adapters.Change{edited}},
		{"edited without a factory label", "issues", "issues_edited_untracked.json", nil},
		{"closed as completed", "issues", "issues_closed_completed.json", []adapters.Change{to(work.Completed, "closed as completed")}},
		{"closed as not planned", "issues", "issues_closed_not_planned.json", []adapters.Change{to(work.WontFix, "closed as not_planned")}},
		{"reopened", "issues", "issues_reopened.json", []adapters.Change{to(work.Design, "reopened")}},
		{"dependency added", "issue_dependencies", "issue_dependencies_blocked_by_added.json", []adapters.Change{added}},
		{"dependency removed", "issue_dependencies", "issue_dependencies_blocked_by_removed.json", []adapters.Change{removed}},
		{"the same dependency from the blocking side", "issue_dependencies", "issue_dependencies_blocking_added.json", nil},
		{"pull request opened", "pull_request", "pull_request_opened.json", []adapters.Change{{Kind: adapters.Output, ExternalID: issue, Pull: opened}}},
		{"draft pull request opened", "pull_request", "pull_request_opened_draft.json", nil},
		{"pull request ready for review", "pull_request", "pull_request_ready_for_review.json", []adapters.Change{{Kind: adapters.Output, ExternalID: issue, Pull: opened}}},
		{"review requesting changes", "pull_request_review", "pull_request_review_changes_requested.json", []adapters.Change{{
			Kind: adapters.Transition, Pull: adapters.Pull{Repo: "Codertocat/Hello-World", URL: pull}, To: work.InProgress, Reason: "changes requested on " + pull,
		}}},
		{"review commenting", "pull_request_review", "pull_request_review_commented.json", nil},
		{"pull request merged", "pull_request", "pull_request_closed_merged.json", []adapters.Change{{Kind: adapters.Output, Pull: merged}}},
		{"pull request closed unmerged", "pull_request", "pull_request_closed.json", []adapters.Change{{Kind: adapters.Output, Pull: closed}}},
		{"a revert merged", "pull_request", "pull_request_closed_merged_revert.json", []adapters.Change{
			{Kind: adapters.Output, Pull: revertPull},
			{Kind: adapters.Revert, Pull: adapters.Pull{Repo: "Codertocat/Hello-World", URL: pull}, ExternalURL: revertPull.URL, At: parse("2019-05-16T10:00:00Z")},
		}},
		{"deployment succeeded", "deployment_status", "deployment_status_success.json", deployment("production", work.DeploySuccess, "2021-02-18T09:47:16Z")},
		{"deployment failed", "deployment_status", "deployment_status_failure.json", deployment("production", work.DeployFailure, "2021-02-18T09:50:00Z")},
		{"deployment to staging", "deployment_status", "deployment_status_staging.json", deployment("staging", work.DeploySuccess, "2021-02-18T09:47:16Z")},
		{"deployment in progress", "deployment_status", "deployment_status_in_progress.json", nil},
		{"release published", "release", "release_published.json", []adapters.Change{{Kind: adapters.Deployment, Deploy: adapters.Deploy{
			Repo: "Codertocat/Hello-World", Environment: github.ReleaseEnvironment, Status: work.DeploySuccess,
			FinishedAt: parse("2019-05-15T15:20:53Z"), ExternalID: "release/11248810", URL: "https://github.com/Codertocat/Hello-World/releases/tag/0.0.1",
		}}}},
		{"prerelease published", "release", "release_prereleased.json", nil},
		{"an event the adapter does not map", "ping", "issues_labeled_ready.json", nil},
	}
	for _, tc := range tests {
		t.Run(tc.row, func(t *testing.T) {
			r, body := delivery(t, tc.event, tc.file)
			a := newAdapter()
			if err := a.Verify(r, body); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			id, changes, err := a.Parse(r, body)
			if err != nil {
				t.Fatal(err)
			}
			if id != "72d3162e-cc78-11e3-81ab-4c9367dc0958" {
				t.Errorf("delivery ID %q", id)
			}
			if !reflect.DeepEqual(changes, tc.want) {
				t.Errorf("changes:\n got %+v\nwant %+v", changes, tc.want)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	t.Run("an organization not on the allowlist", func(t *testing.T) {
		r, body := delivery(t, "issues", "issues_labeled_other_org.json")
		id, _, err := newAdapter().Parse(r, body)
		if !errors.Is(err, github.ErrNotAllowed) || id == "" {
			t.Fatalf("Parse = %q, %v; want the delivery ID and ErrNotAllowed", id, err)
		}
	})
	t.Run("a form-encoded payload", func(t *testing.T) {
		r, _ := delivery(t, "issues", "issues_labeled_ready.json")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		id, _, err := newAdapter().Parse(r, []byte("payload=%7B%7D"))
		if err == nil || id == "" {
			t.Fatalf("Parse = %q, %v; want the delivery ID and an error", id, err)
		}
	})
	t.Run("no delivery ID", func(t *testing.T) {
		r, body := delivery(t, "issues", "issues_labeled_ready.json")
		r.Header.Del("X-Github-Delivery")
		if id, _, err := newAdapter().Parse(r, body); id != "" || err == nil {
			t.Fatalf("Parse = %q, %v; want no ID and an error", id, err)
		}
	})
}

func ptr[T any](v T) *T { return &v }
