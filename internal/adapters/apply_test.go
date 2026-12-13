package adapters_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
)

func TestApply(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	upsert := adapters.Change{
		Kind: adapters.Upsert, ExternalID: "o/r#1", ExternalURL: "https://example.test/1",
		Title: "one", Body: "first", Repos: []string{"o/r"}, State: work.Design,
	}
	const pr = "https://example.test/o/r/pull/7"
	pull := func(status string) adapters.Pull {
		return adapters.Pull{Repo: "o/r", URL: pr, Status: status}
	}
	deploy := adapters.Deploy{Repo: "o/r", Environment: "production", Status: work.DeploySuccess, FinishedAt: time.Now().Add(time.Hour), ExternalID: "d1"}
	staging := deploy
	staging.Environment, staging.ExternalID = "staging", "d2"
	revert := adapters.Change{Kind: adapters.Revert, Pull: pull(""), ExternalURL: "https://example.test/o/r/pull/8", At: time.Now().Add(2 * time.Hour)}
	tests := []struct {
		name       string
		changes    []adapters.Change
		wantResult string
		wantReason string // a substring of the reason; empty wants none
		wantState  string // of o/r#1 afterwards; empty skips
	}{
		{"nothing to do", nil, work.InboundIgnored, "no changes", ""},
		{"create", []adapters.Change{upsert}, work.InboundApplied, "", work.Design},
		{"same upsert again", []adapters.Change{upsert}, work.InboundIgnored, "nothing to change", work.Design},
		{"transition", []adapters.Change{{Kind: adapters.Transition, ExternalID: "o/r#1", To: work.Ready, Reason: "labeled"}}, work.InboundApplied, "", work.Ready},
		{"already there", []adapters.Change{{Kind: adapters.Transition, ExternalID: "o/r#1", To: work.Ready}}, work.InboundIgnored, "already ready", work.Ready},
		{"illegal transition", []adapters.Change{{Kind: adapters.Transition, ExternalID: "o/r#1", To: work.Completed}}, work.InboundIgnored, "illegal transition from ready to completed", work.Ready},
		{"untracked item", []adapters.Change{{Kind: adapters.Transition, ExternalID: "o/r#9", To: work.Ready}}, work.InboundIgnored, "not found", ""},
		{
			"partly applied",
			[]adapters.Change{
				{Kind: adapters.Upsert, ExternalID: "o/r#2", Title: "two", Repos: []string{"o/r"}},
				{Kind: adapters.Transition, ExternalID: "o/r#2", To: work.Ready},
			},
			work.InboundApplied, "already ready", "",
		},
		{"add dependency", []adapters.Change{{Kind: adapters.AddDependency, ExternalID: "o/r#1", BlockedBy: "o/r#2"}}, work.InboundApplied, "", ""},
		{"add it again", []adapters.Change{{Kind: adapters.AddDependency, ExternalID: "o/r#1", BlockedBy: "o/r#2"}}, work.InboundIgnored, "already blocked", ""},
		{"remove dependency", []adapters.Change{{Kind: adapters.RemoveDependency, ExternalID: "o/r#1", BlockedBy: "o/r#2"}}, work.InboundApplied, "", ""},
		{"remove it again", []adapters.Change{{Kind: adapters.RemoveDependency, ExternalID: "o/r#1", BlockedBy: "o/r#2"}}, work.InboundIgnored, "not found", ""},
		{"revert before a deployment", []adapters.Change{revert}, work.InboundIgnored, "not a factory output", ""},
		{"pull request opened", []adapters.Change{{Kind: adapters.Output, ExternalID: "o/r#2", Pull: pull(work.OutputOpen)}}, work.InboundApplied, "", ""},
		{"pull request merged", []adapters.Change{{Kind: adapters.Output, Pull: pull(work.OutputMerged)}}, work.InboundApplied, "", ""},
		{"revert of an output never deployed", []adapters.Change{revert}, work.InboundIgnored, "before a production deployment shipped it", ""},
		{"deployment", []adapters.Change{{Kind: adapters.Deployment, Deploy: deploy}}, work.InboundApplied, "", ""},
		{"the same deployment again", []adapters.Change{{Kind: adapters.Deployment, Deploy: deploy}}, work.InboundIgnored, "already recorded", ""},
		{"a staging deployment", []adapters.Change{{Kind: adapters.Deployment, Deploy: staging}}, work.InboundIgnored, "is not production", ""},
		{"revert", []adapters.Change{revert}, work.InboundApplied, "", ""},
		{"the same revert again", []adapters.Change{revert}, work.InboundIgnored, "already recorded", ""},
		{"ignored with reason", []adapters.Change{{Kind: adapters.Ignore, ExternalID: "o/r#1", Reason: `unknown status "QA"`}}, work.InboundIgnored, `unknown status "QA"`, ""},
		{"ignored without reason", []adapters.Change{{Kind: adapters.Ignore, ExternalID: "o/r#1"}}, work.InboundIgnored, "ignored", ""},
		{"unknown kind", []adapters.Change{{Kind: "explode", ExternalID: "o/r#1"}}, work.InboundIgnored, "unknown change kind", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, reason, err := adapters.Apply(ctx, svc, "test", tc.changes)
			if err != nil {
				t.Fatal(err)
			}
			if result != tc.wantResult {
				t.Errorf("result = %q, want %q (reason %q)", result, tc.wantResult, reason)
			}
			if (tc.wantReason == "") != (reason == "") || !strings.Contains(reason, tc.wantReason) {
				t.Errorf("reason = %q, want one containing %q", reason, tc.wantReason)
			}
			if tc.wantState == "" {
				return
			}
			item, err := svc.GetBySource(ctx, "test", "o/r#1")
			if err != nil {
				t.Fatal(err)
			}
			if item.State != tc.wantState {
				t.Errorf("state = %q, want %q", item.State, tc.wantState)
			}
		})
	}

	// What Apply did is recorded as the adapter, named by its source.
	item, err := svc.GetBySource(ctx, "test", "o/r#1")
	if err != nil {
		t.Fatal(err)
	}
	events, err := svc.Events(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("no events")
	}
	for _, e := range events {
		if e.ActorKind != work.ActorAdapter || e.ActorID != "test" {
			t.Errorf("event %s by %s %s, want adapter test", e.Type, e.ActorKind, e.ActorID)
		}
	}
}

// inReview makes an item in_review with one open pull request, as a worker
// that finished leaves it.
func inReview(t *testing.T, svc *work.Service, externalID string, pull adapters.Pull) string {
	t.Helper()
	ctx := context.Background()
	someone := work.Actor{Kind: work.ActorUser, ID: "tester"}
	res, err := svc.Upsert(ctx, work.NewItem{Source: "test", ExternalID: externalID, Title: externalID, Repos: []string{pull.Repo}}, someone)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Item.ID
	if _, err := svc.Transition(ctx, id, work.InProgress, "", someone); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordOutput(ctx, id, work.OutputInput{Repo: pull.Repo, Kind: work.KindPullRequest, Branch: pull.Branch, URL: pull.URL, Status: work.OutputOpen}, someone); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishOutputs(ctx, id, someone); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApplyPullRequests(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	recorded := adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/1", Branch: "factory/1"}
	id := inReview(t, svc, "o/r#1", recorded)
	if _, err := svc.Upsert(ctx, work.NewItem{Source: "test", ExternalID: "o/r#2", Title: "two", Repos: []string{"o/r"}}, work.Actor{Kind: work.ActorUser, ID: "tester"}); err != nil {
		t.Fatal(err)
	}
	pull := func(p adapters.Pull, status string) adapters.Pull { p.Status = status; return p }
	persons := adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/7", Branch: "fix-two"}

	tests := []struct {
		name       string
		change     adapters.Change
		wantResult string
		wantReason string
	}{
		{"opened, already recorded", adapters.Change{Kind: adapters.Output, ExternalID: "o/r#1", Pull: pull(recorded, work.OutputOpen)}, work.InboundIgnored, "already recorded"},
		{"opened, linked to a tracked issue", adapters.Change{Kind: adapters.Output, ExternalID: "o/r#2", Pull: pull(persons, work.OutputOpen)}, work.InboundApplied, ""},
		{"opened, linked to nothing tracked", adapters.Change{Kind: adapters.Output, ExternalID: "o/r#9", Pull: pull(adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/8"}, work.OutputOpen)}, work.InboundIgnored, "not found"},
		{"opened, linked to nothing", adapters.Change{Kind: adapters.Output, Pull: pull(adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/8"}, work.OutputOpen)}, work.InboundIgnored, "not found"},
		{"merged, never recorded", adapters.Change{Kind: adapters.Output, ExternalID: "o/r#2", Pull: pull(adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/9"}, work.OutputMerged)}, work.InboundIgnored, "not recorded"},
		{"changes requested", adapters.Change{Kind: adapters.Transition, Pull: recorded, To: work.InProgress, Reason: "changes requested"}, work.InboundApplied, ""},
		{"changes requested on an unrecorded pull request", adapters.Change{Kind: adapters.Transition, Pull: adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/99"}, To: work.InProgress}, work.InboundIgnored, "not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, reason, err := adapters.Apply(ctx, svc, "test", []adapters.Change{tc.change})
			if err != nil {
				t.Fatal(err)
			}
			if result != tc.wantResult || (tc.wantReason == "") != (reason == "") || !strings.Contains(reason, tc.wantReason) {
				t.Errorf("got %q %q, want %q with %q", result, reason, tc.wantResult, tc.wantReason)
			}
		})
	}
	if got, err := svc.PullItem(ctx, "o/r", persons.URL); err != nil || got.ExternalID == nil || *got.ExternalID != "o/r#2" {
		t.Errorf("the person's pull request belongs to %v (%v), want o/r#2", got.ExternalID, err)
	}
	if item, _ := svc.Get(ctx, id); item.State != work.InProgress {
		t.Errorf("after changes requested the item is %s, want in_progress", item.State)
	}
}

// The poller (#55) and the webhook adapter observe the same merge or close
// through work.Service.ObservePull, in either order, and leave one result.
func TestApplyAgreesWithThePoller(t *testing.T) {
	poller := work.Actor{Kind: work.ActorSystem, ID: "poller"}
	for _, status := range []string{work.OutputMerged, work.OutputClosed} {
		for _, pollFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, poll first %v", status, pollFirst), func(t *testing.T) {
				ctx := context.Background()
				svc := work.New(dbtest.NewDB(t))
				p := adapters.Pull{Repo: "o/r", URL: "https://github.com/o/r/pull/1", Branch: "factory/1", SHA: "abc", Status: status}
				id := inReview(t, svc, "o/r#1", p)
				poll := func() {
					if _, err := svc.ObservePull(ctx, id, work.OutputInput{Repo: p.Repo, Kind: work.KindPullRequest, Branch: p.Branch, URL: p.URL, SHA: p.SHA, Status: status}, poller); err != nil {
						t.Fatal(err)
					}
				}
				hook := func() string {
					result, _, err := adapters.Apply(ctx, svc, "test", []adapters.Change{{Kind: adapters.Output, Pull: p}})
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				var second string
				if pollFirst {
					poll()
					second = hook()
				} else {
					if got := hook(); got != work.InboundApplied {
						t.Fatalf("webhook first: %s, want applied", got)
					}
					poll()
				}
				if pollFirst && second != work.InboundIgnored {
					t.Errorf("webhook after the poll: %s, want ignored", second)
				}
				item, err := svc.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]string{work.OutputMerged: work.Completed, work.OutputClosed: work.Blocked}[status]
				if item.State != want {
					t.Errorf("item is %s, want %s", item.State, want)
				}
				outputs, _ := svc.Outputs(ctx, id)
				if len(outputs) != 1 || outputs[0].Status != status {
					t.Errorf("outputs %+v, want the one pull request %s", outputs, status)
				}
				events, _ := svc.Events(ctx, id)
				moves := 0
				for _, e := range events {
					if e.Type == work.EventTransition && e.ToState != nil && *e.ToState == want {
						moves++
					}
				}
				if moves != 1 {
					t.Errorf("%d moves to %s, want 1", moves, want)
				}
			})
		}
	}
}

func TestApplyIgnore(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name       string
		change     adapters.Change
		wantReason string
	}{
		{"with reason", adapters.Change{Kind: adapters.Ignore, ExternalID: "FAC-1", Reason: `unknown Jira status "QA"`}, `unknown Jira status "QA"`},
		{"empty reason", adapters.Change{Kind: adapters.Ignore, ExternalID: "FAC-1"}, "ignored"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, reason, err := adapters.Apply(ctx, nil, "jira", []adapters.Change{tc.change})
			if err != nil {
				t.Fatal(err)
			}
			if result != work.InboundIgnored {
				t.Errorf("result = %q, want %q (reason %q)", result, work.InboundIgnored, reason)
			}
			if !strings.Contains(reason, tc.wantReason) {
				t.Errorf("reason = %q, want one containing %q", reason, tc.wantReason)
			}
		})
	}
}
