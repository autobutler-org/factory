package work_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/lease"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/work"
)

func finalEvent(t *testing.T, svc *work.Service, id string) db.WorkEvent {
	t.Helper()
	events, err := svc.Events(context.Background(), id)
	if err != nil || len(events) == 0 {
		t.Fatalf("events: %v %v", events, err)
	}
	return events[len(events)-1]
}

func TestLocalClaimAndRelease(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	alice := work.Actor{Kind: work.ActorUser, ID: "token:alice"}
	bob := work.Actor{Kind: work.ActorUser, ID: "token:bob"}
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a"}})

	got, err := svc.ClaimLocal(ctx, item.ID, alice)
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.LocalWorker(ctx, alice.ID)
	if err != nil || w.Kind != work.WorkerLocal || w.Name != alice.ID {
		t.Fatalf("alice's local worker: %+v %v", w, err)
	}
	if got.State != work.InProgress || got.ClaimedBy == nil || *got.ClaimedBy != w.ID || got.LeaseExpiresAt == nil {
		t.Fatalf("claimed: %+v", got)
	}
	e := finalEvent(t, svc, item.ID)
	if e.Type != work.EventClaimed || e.ActorKind != work.ActorUser || e.ActorID != alice.ID || deref(e.ToState) != work.InProgress {
		t.Fatalf("claim event: %+v", e)
	}
	if again, err := svc.LocalWorker(ctx, alice.ID); err != nil || again.ID != w.ID {
		t.Fatalf("the same person got another worker: %+v %v", again, err)
	}

	// A claimed item cannot be claimed again, and only its holder releases it.
	var te *work.TransitionError
	if _, err := svc.ClaimLocal(ctx, item.ID, bob); !errors.As(err, &te) {
		t.Fatalf("second claim: %v, want a TransitionError", err)
	}
	if _, err := svc.ReleaseLocal(ctx, item.ID, bob, ""); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("release by bob: %v, want ErrNotClaimant", err)
	}
	got, err = svc.ReleaseLocal(ctx, item.ID, alice, "done for today")
	if err != nil || got.State != work.Ready || got.Attempts != 0 {
		t.Fatalf("release: %+v %v", got, err)
	}
	e = finalEvent(t, svc, item.ID)
	if e.Type != work.EventReleased || e.ActorID != alice.ID || deref(e.FromState) != work.InProgress || deref(e.ToState) != work.Ready {
		t.Fatalf("release event: %+v", e)
	}
	if _, err := svc.ReleaseLocal(ctx, item.ID, alice, ""); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("release twice: %v, want ErrNotClaimant", err)
	}
	if _, err := svc.ClaimLocal(ctx, "00000000-0000-4000-8000-000000000000", alice); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("unknown item: %v", err)
	}
	if _, err := svc.ClaimLocal(ctx, item.ID, work.Actor{Kind: work.ActorUser}); !errors.Is(err, work.ErrInvalid) {
		t.Fatalf("no principal: %v", err)
	}
}

func TestStealFromAClusterWorker(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	admin := work.Actor{Kind: work.ActorUser, ID: "token:admin"}
	cluster := register(t, svc, "worker-abc")
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a"}})

	// Nothing to steal from an item that is not being worked.
	if _, err := svc.Steal(ctx, item.ID, admin); !errors.Is(err, work.ErrNotStealable) {
		t.Fatalf("steal a ready item: %v, want ErrNotStealable", err)
	}
	c := mustClaim(t, svc, cluster.ID, "o/a/workspace")

	got, err := svc.Steal(ctx, item.ID, admin)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := svc.LocalWorker(ctx, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != work.InProgress || got.ClaimedBy == nil || *got.ClaimedBy != mine.ID {
		t.Fatalf("stolen: %+v", got)
	}
	e := finalEvent(t, svc, item.ID)
	var payload struct {
		WorkerID string   `json:"worker_id"`
		From     []string `json:"from_workers"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if e.Type != work.EventStolen || e.ActorKind != work.ActorUser || e.ActorID != admin.ID ||
		payload.WorkerID != mine.ID || !slices.Equal(payload.From, []string{cluster.ID}) {
		t.Fatalf("steal event: %+v %+v", e, payload)
	}

	// The cluster worker loses it at its next heartbeat, and is refused on
	// its next report.
	if held, err := svc.Heartbeat(ctx, cluster.ID); err != nil || len(held) != 0 {
		t.Fatalf("cluster still holds %v (%v)", held, err)
	}
	if _, err := svc.ReportStepStage(ctx, c.Step.ID, cluster.ID, "x", nil); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("late stage report: %v, want ErrNotClaimant", err)
	}
	if _, err := svc.ReportStepResult(ctx, c.Step.ID, cluster.ID, succeed(`{}`)); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("late result: %v, want ErrNotClaimant", err)
	}
	if g, err := svc.Graph(ctx, item.ID); err != nil || g.Graph.State != work.GraphHandedOver {
		t.Fatalf("graph: %+v %v", g.Graph, err)
	}
	if st := states(t, svc, item.ID); st["o/a/workspace"] != plan.Canceled {
		t.Fatalf("steps: %v", st)
	}
	if _, ok := claimStep(t, svc, cluster.ID, ""); ok {
		t.Fatal("the cluster claimed a step of a stolen item")
	}
	// The thief holds it now and can heartbeat and release it.
	if held, _ := svc.Heartbeat(ctx, mine.ID); !slices.Equal(held, []string{item.ID}) {
		t.Fatalf("thief holds %v", held)
	}
	if _, err := svc.Steal(ctx, item.ID, admin); !errors.Is(err, work.ErrNotStealable) {
		t.Fatalf("steal from yourself: %v, want ErrNotStealable", err)
	}
}

func TestStealFromAnotherLocalClaim(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	alice := work.Actor{Kind: work.ActorUser, ID: "token:alice"}
	admin := work.Actor{Kind: work.ActorUser, ID: "token:admin"}
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a"}})
	if _, err := svc.ClaimLocal(ctx, item.ID, alice); err != nil {
		t.Fatal(err)
	}
	aliceWorker, _ := svc.LocalWorker(ctx, alice.ID)
	if _, err := svc.Steal(ctx, item.ID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportStage(ctx, item.ID, aliceWorker.ID, "x", nil); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("former holder's report: %v, want ErrNotClaimant", err)
	}
	if _, err := svc.ReleaseLocal(ctx, item.ID, alice, ""); !errors.Is(err, lease.ErrNotClaimant) {
		t.Fatalf("former holder's release: %v, want ErrNotClaimant", err)
	}
	if _, err := svc.ReleaseLocal(ctx, item.ID, admin, ""); err != nil {
		t.Fatalf("thief's release: %v", err)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestListClaimedByPrincipal(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	alice := work.Actor{Kind: work.ActorUser, ID: "token:alice"}
	bob := work.Actor{Kind: work.ActorUser, ID: "token:bob"}
	unclaimed := work.Actor{Kind: work.ActorUser, ID: "token:carol"}

	itemA := mustCreate(t, svc, work.NewItem{Title: "a", Repos: []string{"o/a"}})
	itemB := mustCreate(t, svc, work.NewItem{Title: "b", Repos: []string{"o/a"}})
	_ = mustCreate(t, svc, work.NewItem{Title: "c", Repos: []string{"o/a"}})

	// Listing for a principal that has never claimed anything returns empty and creates no worker.
	items, next, err := svc.List(ctx, work.Filter{ClaimedByPrincipal: unclaimed.ID})
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("list before any claim = %+v %q %v, want empty", items, next, err)
	}
	workers, err := svc.Workers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		if w.Name == unclaimed.ID {
			t.Errorf("List created a local worker for %s", unclaimed.ID)
		}
	}

	if _, err := svc.ClaimLocal(ctx, itemA.ID, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimLocal(ctx, itemB.ID, bob); err != nil {
		t.Fatal(err)
	}

	gotA, _, err := svc.List(ctx, work.Filter{ClaimedByPrincipal: alice.ID})
	if err != nil || len(gotA) != 1 || gotA[0].ID != itemA.ID {
		t.Errorf("alice's items = %+v %v, want [%s]", gotA, err, itemA.ID)
	}
	gotB, _, err := svc.List(ctx, work.Filter{ClaimedByPrincipal: bob.ID})
	if err != nil || len(gotB) != 1 || gotB[0].ID != itemB.ID {
		t.Errorf("bob's items = %+v %v, want [%s]", gotB, err, itemB.ID)
	}

	// ClaimedBy and ClaimedByPrincipal together are rejected.
	if _, _, err := svc.List(ctx, work.Filter{ClaimedBy: "00000000-0000-4000-8000-000000000001", ClaimedByPrincipal: alice.ID}); !errors.Is(err, work.ErrInvalid) {
		t.Errorf("both ClaimedBy and ClaimedByPrincipal = %v, want ErrInvalid", err)
	}
}

func TestListRejectsClaimedByAndPrincipalWithoutDB(t *testing.T) {
	svc := work.New(nil)
	_, _, err := svc.List(context.Background(), work.Filter{
		ClaimedBy:          "00000000-0000-4000-8000-000000000001",
		ClaimedByPrincipal: "token:alice",
	})
	if !errors.Is(err, work.ErrInvalid) {
		t.Errorf("List with both ClaimedBy and ClaimedByPrincipal = %v, want ErrInvalid", err)
	}
}
