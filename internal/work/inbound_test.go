package work_test

import (
	"context"
	"errors"
	"testing"

	"github.com/autobutler-org/factory/internal/work"
)

func TestReceiveDelivery(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	d := work.Delivery{Source: "test", ID: "d1", Headers: map[string][]string{"X-Event": {"issues"}}, Payload: []byte(`{"a":1}`), Actor: "user/api"}

	fresh, err := svc.ReceiveDelivery(ctx, d)
	if err != nil || !fresh {
		t.Fatalf("first receive: fresh %v, err %v; want a fresh delivery", fresh, err)
	}
	// In flight: a second copy is a replay.
	if fresh, err := svc.ReceiveDelivery(ctx, d); err != nil || fresh {
		t.Fatalf("receive while in flight: fresh %v, err %v; want a replay", fresh, err)
	}
	if err := svc.FinishDelivery(ctx, "test", "d1", work.InboundApplied, ""); err != nil {
		t.Fatal(err)
	}
	// A new service on the same database is a restarted server: still a replay.
	if fresh, err := work.New(pool).ReceiveDelivery(ctx, d); err != nil || fresh {
		t.Fatalf("receive after restart: fresh %v, err %v; want a replay", fresh, err)
	}
	// The same delivery ID from another source is another delivery.
	if fresh, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: "other", ID: "d1", Payload: []byte("{}")}); err != nil || !fresh {
		t.Fatalf("other source: fresh %v, err %v; want fresh", fresh, err)
	}

	var result, reason, actor string
	var headers []byte
	if err := pool.QueryRow(ctx, `SELECT result, error, headers, actor FROM inbound_events WHERE source = 'test' AND delivery_id = 'd1'`).
		Scan(&result, &reason, &headers, &actor); err != nil {
		t.Fatal(err)
	}
	if result != work.InboundApplied || reason != "" || string(headers) != `{"X-Event": ["issues"]}` || actor != "user/api" {
		t.Errorf("stored row: result %q, error %q, headers %s, actor %q", result, reason, headers, actor)
	}
}

func TestReceiveDeliveryRetriesAnError(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	d := work.Delivery{Source: "test", ID: "d1", Payload: []byte("{}")}
	for _, result := range []string{work.InboundError, work.InboundIgnored} {
		if _, err := svc.ReceiveDelivery(ctx, d); err != nil {
			t.Fatal(err)
		}
		if err := svc.FinishDelivery(ctx, "test", "d1", result, "why"); err != nil {
			t.Fatal(err)
		}
	}
	// The error was taken back and then ignored: now it is a replay.
	if fresh, err := svc.ReceiveDelivery(ctx, d); err != nil || fresh {
		t.Fatalf("receive after ignored: fresh %v, err %v; want a replay", fresh, err)
	}
}

func TestFinishDeliveryUnknown(t *testing.T) {
	svc, _ := newService(t)
	err := svc.FinishDelivery(context.Background(), "test", "nope", work.InboundApplied, "")
	if !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestGetBySource(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	item := mustCreate(t, svc, work.NewItem{Source: "test", ExternalID: "o/r#1", Title: "one"})
	got, err := svc.GetBySource(ctx, "test", "o/r#1")
	if err != nil || got.ID != item.ID {
		t.Fatalf("GetBySource = %v, %v; want %s", got.ID, err, item.ID)
	}
	if _, err := svc.GetBySource(ctx, "test", "o/r#2"); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("missing item: err = %v, want ErrNotFound", err)
	}
}

func TestPullItem(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	item := mustCreate(t, svc, work.NewItem{Title: "one", Repos: []string{"o/r"}})
	pull := work.OutputInput{Repo: "o/r", Kind: work.KindPullRequest, URL: "https://github.com/o/r/pull/1", Status: work.OutputOpen}
	if _, err := svc.RecordOutput(ctx, item.ID, pull, user); err != nil {
		t.Fatal(err)
	}
	got, err := svc.PullItem(ctx, "o/r", pull.URL)
	if err != nil || got.ID != item.ID {
		t.Fatalf("PullItem = %v, %v; want %s", got.ID, err, item.ID)
	}
	if _, err := svc.PullItem(ctx, "o/r", "https://github.com/o/r/pull/2"); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("unrecorded pull request: err = %v, want ErrNotFound", err)
	}
}

func TestTakeDelivery(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	d := work.Delivery{Source: "test", ID: "d1", Headers: map[string][]string{"X-Event": {"issues"}}, Payload: []byte(`{"a":1}`)}
	if _, err := svc.ReceiveDelivery(ctx, d); err != nil {
		t.Fatal(err)
	}
	// Unprocessed, as a server that died while applying it leaves it, then
	// each result in turn: every one can be taken back.
	for _, result := range []string{"", work.InboundApplied, work.InboundIgnored, work.InboundRejected, work.InboundError} {
		if result != "" {
			if err := svc.FinishDelivery(ctx, "test", "d1", result, "why"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := svc.TakeDelivery(ctx, "test", "d1")
		if err != nil {
			t.Fatalf("take after %q: %v", result, err)
		}
		if got.ID != "d1" || string(got.Payload) != `{"a":1}` || got.Headers["X-Event"][0] != "issues" {
			t.Errorf("took %+v, want the stored delivery", got)
		}
		// Taken, it is in flight: a delivery of it now is a replay.
		if fresh, err := svc.ReceiveDelivery(ctx, d); err != nil || fresh {
			t.Errorf("receive while taken: fresh %v, err %v; want a replay", fresh, err)
		}
	}
	if _, err := svc.TakeDelivery(ctx, "test", "nope"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("unknown delivery: err = %v, want ErrNotFound", err)
	}
}

func TestDeliveriesRejectsUnknownResult(t *testing.T) {
	svc := work.New(nil)
	if _, err := svc.Deliveries(context.Background(), work.DeliveryFilter{Result: "bogus"}); !errors.Is(err, work.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestDeliveries(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)

	empty, err := svc.Deliveries(ctx, work.DeliveryFilter{})
	if err != nil {
		t.Fatalf("empty deliveries: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty deliveries = %#v, want non-nil empty slice", empty)
	}

	seed := []struct {
		source, id, actor, result, reason string
	}{
		{"github", "gh-1", "", work.InboundApplied, ""},
		{"github", "gh-2", "", work.InboundIgnored, "not tracked"},
		{"api", "work-1", "user/alice", work.InboundRejected, "bad payload"},
		{"api", "work-2", "user/bob", work.InboundError, "db down"},
		{"github", "gh-3", "", "", ""},
	}
	for _, s := range seed {
		if _, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: s.source, ID: s.id, Payload: []byte("{}"), Actor: s.actor}); err != nil {
			t.Fatal(err)
		}
		if s.result != "" {
			if err := svc.FinishDelivery(ctx, s.source, s.id, s.result, s.reason); err != nil {
				t.Fatal(err)
			}
		}
	}

	all, err := svc.Deliveries(ctx, work.DeliveryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(seed) {
		t.Fatalf("got %d deliveries, want %d", len(all), len(seed))
	}
	// Newest first: gh-3 is in flight, reported as processing with nil ProcessedAt.
	if all[0].DeliveryID != "gh-3" || all[0].Result != work.InboundProcessing || all[0].ProcessedAt != nil {
		t.Errorf("first delivery = %+v, want gh-3 processing with nil ProcessedAt", all[0])
	}
	if all[1].DeliveryID != "work-2" || all[1].Actor != "user/bob" || all[1].Error != "db down" || all[1].ProcessedAt == nil {
		t.Errorf("second delivery = %+v, want work-2 error with actor and reason", all[1])
	}

	// Filter by source.
	apiOnly, err := svc.Deliveries(ctx, work.DeliveryFilter{Source: "api"})
	if err != nil || len(apiOnly) != 2 || apiOnly[0].DeliveryID != "work-2" || apiOnly[1].DeliveryID != "work-1" {
		t.Errorf("source=api: got %+v, %v", apiOnly, err)
	}

	// Filter by processing matches NULL result rows.
	inFlight, err := svc.Deliveries(ctx, work.DeliveryFilter{Result: work.InboundProcessing})
	if err != nil || len(inFlight) != 1 || inFlight[0].DeliveryID != "gh-3" {
		t.Errorf("result=processing: got %+v, %v", inFlight, err)
	}

	// Filter by both source and result.
	ignoredGH, err := svc.Deliveries(ctx, work.DeliveryFilter{Source: "github", Result: work.InboundIgnored})
	if err != nil || len(ignoredGH) != 1 || ignoredGH[0].DeliveryID != "gh-2" || ignoredGH[0].Error != "not tracked" {
		t.Errorf("source=github&result=ignored: got %+v, %v", ignoredGH, err)
	}

	// Limit caps the result set.
	limited, err := svc.Deliveries(ctx, work.DeliveryFilter{Limit: 2})
	if err != nil || len(limited) != 2 || limited[0].DeliveryID != "gh-3" || limited[1].DeliveryID != "work-2" {
		t.Errorf("limit=2: got %+v, %v", limited, err)
	}
}
