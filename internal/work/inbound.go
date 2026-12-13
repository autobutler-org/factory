package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/jackc/pgx/v5"
)

// How a webhook delivery ended, as inbound_events records it. InboundProcessing
// is reported when result is NULL in the database (in flight, or the server
// stopped while applying it).
const (
	InboundApplied    = "applied"
	InboundIgnored    = "ignored"
	InboundRejected   = "rejected"
	InboundError      = "error"
	InboundProcessing = "processing"

	defaultDeliveriesLimit = 50
)

// Delivery is one webhook delivery an input adapter received, or one call
// to the API input adapter: its source, the ID the sender gave it, what was
// sent, and, for an API call, the caller as "kind/id", such as user/shared-token.
type Delivery struct {
	Source  string
	ID      string
	Headers map[string][]string
	Payload []byte
	Actor   string
}

// ReceiveDelivery stores d before it is applied and reports whether it is
// new. It reports false, and changes nothing, when the same source and ID
// was already processed or is being processed now: a replay. A delivery
// whose last attempt ended in InboundError is taken back and reported new,
// so a retry can apply it. A delivery whose server died while applying it
// stays unprocessed and counts as a replay, so it is never applied twice at
// once; TakeDelivery (`factory adapters replay`) applies it again.
func (s *Service) ReceiveDelivery(ctx context.Context, d Delivery) (bool, error) {
	headers, err := json.Marshal(d.Headers)
	if err != nil {
		return false, fmt.Errorf("encode delivery headers: %w", err)
	}
	payload := d.Payload
	if payload == nil {
		payload = []byte{}
	}
	_, err = db.New(s.pool).ReceiveInbound(ctx, db.ReceiveInboundParams{Source: d.Source, DeliveryID: d.ID, Headers: headers, Payload: payload, Actor: d.Actor})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("store delivery %s from %s: %w", d.ID, d.Source, err)
	}
	return true, nil
}

// FinishDelivery records how a received delivery ended: one of the Inbound
// results, and why when it did not simply apply.
func (s *Service) FinishDelivery(ctx context.Context, source, id, result, reason string) error {
	_, err := db.New(s.pool).FinishInbound(ctx, db.FinishInboundParams{Source: source, DeliveryID: id, Result: result, Error: reason})
	return notFound(err, "delivery "+id+" from "+source)
}

// GetBySource returns the item a tracker knows as externalID.
func (s *Service) GetBySource(ctx context.Context, source, externalID string) (db.WorkItem, error) {
	item, err := db.New(s.pool).GetItemBySource(ctx, db.GetItemBySourceParams{Source: &source, ExternalID: &externalID})
	return item, notFound(err, "work item "+source+":"+externalID)
}

// PullItem returns the item that recorded the pull request url in repo.
func (s *Service) PullItem(ctx context.Context, repo, url string) (db.WorkItem, error) {
	item, err := db.New(s.pool).GetPullRequestItem(ctx, db.GetPullRequestItemParams{Repo: repo, Url: url})
	return item, notFound(err, "the work item of pull request "+url)
}

// TakeDelivery takes a stored delivery back to apply it again, whatever its
// result was, and returns it as it was received. Until FinishDelivery
// records the new result, a delivery of it is a replay.
func (s *Service) TakeDelivery(ctx context.Context, source, id string) (Delivery, error) {
	row, err := db.New(s.pool).TakeInbound(ctx, db.TakeInboundParams{Source: source, DeliveryID: id})
	if err != nil {
		return Delivery{}, notFound(err, "delivery "+id+" from "+source)
	}
	d := Delivery{Source: row.Source, ID: row.DeliveryID, Payload: row.Payload, Actor: row.Actor}
	if err := json.Unmarshal(row.Headers, &d.Headers); err != nil {
		return Delivery{}, fmt.Errorf("decode the headers of delivery %s: %w", id, err)
	}
	return d, nil
}

// DeliveryFilter narrows Deliveries. Empty fields do not filter. Limit defaults
// to 50 and is capped at 200.
type DeliveryFilter struct {
	Source string
	Result string
	Limit  int
}

// DeliverySummary is the metadata of one stored inbound delivery, without its
// headers or payload bytes. Result is InboundProcessing while the delivery has
// no recorded result yet.
type DeliverySummary struct {
	Source      string     `json:"source"`
	DeliveryID  string     `json:"delivery_id"`
	ReceivedAt  time.Time  `json:"received_at"`
	ProcessedAt *time.Time `json:"processed_at"`
	Result      string     `json:"result"`
	Error       string     `json:"error"`
	Actor       string     `json:"actor"`
}

// Deliveries returns stored inbound deliveries matching f, newest first,
// without their headers or payload bytes.
func (s *Service) Deliveries(ctx context.Context, f DeliveryFilter) ([]DeliverySummary, error) {
	switch f.Result {
	case "", InboundApplied, InboundIgnored, InboundRejected, InboundError, InboundProcessing:
	default:
		return nil, fmt.Errorf("%w: result must be applied, ignored, rejected, error or processing, not %q", ErrInvalid, f.Result)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultDeliveriesLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	rows, err := db.New(s.pool).ListInbound(ctx, db.ListInboundParams{
		Source:  f.Source,
		Result:  f.Result,
		MaxRows: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list deliveries: %w", err)
	}
	out := make([]DeliverySummary, 0, len(rows))
	for _, r := range rows {
		result := InboundProcessing
		if r.Result != nil && *r.Result != "" {
			result = *r.Result
		}
		out = append(out, DeliverySummary{
			Source:      r.Source,
			DeliveryID:  r.DeliveryID,
			ReceivedAt:  r.ReceivedAt,
			ProcessedAt: r.ProcessedAt,
			Result:      result,
			Error:       r.Error,
			Actor:       r.Actor,
		})
	}
	return out, nil
}
