package work

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/jackc/pgx/v5"
)

// EventStolen is written when a person takes an item from whoever was
// working it (#12).
const EventStolen = "stolen"

// ErrNotStealable is returned when stealing an item that nobody else is
// working: it is not in_progress, or the caller already holds it.
var ErrNotStealable = errors.New("item cannot be stolen")

// LocalWorker returns the local worker a person or script works through,
// registering it the first time: the worker of kind local named after the
// principal. A person's local claims are held by it, so the lease rules that
// apply to every claim apply to theirs.
func (s *Service) LocalWorker(ctx context.Context, principal string) (db.Worker, error) {
	if principal == "" {
		return db.Worker{}, fmt.Errorf("%w: a local claim needs the principal who makes it", ErrInvalid)
	}
	return s.RegisterWorker(ctx, WorkerInput{Name: principal, Kind: WorkerLocal})
}

// ClaimLocal is a person's claim of a ready item for their own machine: Claim
// through the person's local worker, recorded as the person.
func (s *Service) ClaimLocal(ctx context.Context, id string, actor Actor) (db.WorkItem, error) {
	w, err := s.LocalWorker(ctx, actor.ID)
	if err != nil {
		return db.WorkItem{}, err
	}
	var item db.WorkItem
	err = s.inTx(ctx, func(q *db.Queries) error {
		current, err := q.GetItemForUpdate(ctx, id)
		if err != nil {
			return notFound(err, "work item "+id)
		}
		if _, err := transition(ctx, q, current, InProgress, "", actor, EventClaimed, map[string]any{"worker_id": w.ID}); err != nil {
			return err
		}
		item, err = s.handOver(ctx, q, id, w.ID)
		return err
	})
	return item, err
}

// handOver ends the item's graph, canceling its unfinished steps, and gives
// the whole item to workerID under a new lease. The caller holds the row
// lock.
func (s *Service) handOver(ctx context.Context, q *db.Queries, id, workerID string) (db.WorkItem, error) {
	if err := endGraph(ctx, q, id, GraphHandedOver); err != nil {
		return db.WorkItem{}, err
	}
	item, err := q.SetClaim(ctx, db.SetClaimParams{ID: id, WorkerID: &workerID, LeaseSeconds: s.policy.Lease.Seconds()})
	if err != nil {
		return db.WorkItem{}, fmt.Errorf("set claim: %w", err)
	}
	return item, nil
}

// ReleaseLocal gives back an item the person holds through their local
// worker: in_progress to ready, not counted as an attempt, recorded as the
// person. Anyone else gets lease.ErrNotClaimant.
func (s *Service) ReleaseLocal(ctx context.Context, id string, actor Actor, reason string) (db.WorkItem, error) {
	w, err := s.LocalWorker(ctx, actor.ID)
	if err != nil {
		return db.WorkItem{}, err
	}
	return s.asClaimant(ctx, id, w.ID, func(q *db.Queries, item db.WorkItem, _ Actor) (db.WorkItem, error) {
		return transition(ctx, q, item, Ready, reason, actor, EventReleased, map[string]any{"worker_id": w.ID})
	})
}

// Steal takes an in_progress item from whoever works it, a cluster worker's
// step or another local claim, and gives it whole to the person's local
// worker. The graph is handed over and its unfinished steps canceled, so the
// former holder finds it missing from its next heartbeat and is refused
// (lease.ErrNotClaimant) on its next report. The item stays in_progress. The
// stolen event records the person as the actor, their worker, and the
// workers that held the item or its running steps.
func (s *Service) Steal(ctx context.Context, id string, actor Actor) (db.WorkItem, error) {
	w, err := s.LocalWorker(ctx, actor.ID)
	if err != nil {
		return db.WorkItem{}, err
	}
	var item db.WorkItem
	err = s.inTx(ctx, func(q *db.Queries) error {
		current, err := q.GetItemForUpdate(ctx, id)
		if err != nil {
			return notFound(err, "work item "+id)
		}
		if current.State != InProgress {
			return fmt.Errorf("work item %s is %s; only an in_progress item can be stolen: %w", id, current.State, ErrNotStealable)
		}
		if current.ClaimedBy != nil && *current.ClaimedBy == w.ID {
			return fmt.Errorf("work item %s: %s already holds it: %w", id, actor.ID, ErrNotStealable)
		}
		from, err := holders(ctx, q, current)
		if err != nil {
			return err
		}
		if item, err = s.handOver(ctx, q, id, w.ID); err != nil {
			return err
		}
		_, err = writeEvent(ctx, q, id, actor, EventStolen, "", "", map[string]any{"worker_id": w.ID, "from_workers": from})
		return err
	})
	return item, err
}

// holders lists the workers that hold the item (a local claim) or a running
// step of its current graph.
func holders(ctx context.Context, q *db.Queries, item db.WorkItem) ([]string, error) {
	out := []string{}
	if item.ClaimedBy != nil {
		out = append(out, *item.ClaimedBy)
	}
	g, err := q.CurrentGraph(ctx, item.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read graph: %w", err)
	}
	steps, err := q.ListSteps(ctx, g.ID)
	if err != nil {
		return nil, fmt.Errorf("list steps: %w", err)
	}
	for _, st := range steps {
		if st.ClaimedBy != nil && !slices.Contains(out, *st.ClaimedBy) {
			out = append(out, *st.ClaimedBy)
		}
	}
	return out, nil
}
