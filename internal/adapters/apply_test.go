package adapters_test

import (
	"context"
	"strings"
	"testing"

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
