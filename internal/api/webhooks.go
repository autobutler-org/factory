package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/work"
)

// webhook is POST /webhooks/{source}: one delivery to an input adapter. The
// guards run in order: size cap (observe's MaxBodyBytes), signature, rate
// limit, replay, parse, apply. A delivery is stored only once its signature
// holds; one the work service refuses is a 200 "ignored", so the sender does
// not retry it.
func (h handlers) webhook(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	a, ok := h.adapters[source]
	if !ok {
		writeError(w, r, http.StatusNotFound, "not_found", fmt.Sprintf("no input adapter for source %q", source), nil)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			err = fmt.Errorf("%w: read the delivery: %w", errMalformed, err)
		}
		h.fail(w, r, err)
		return
	}
	if err := a.Verify(r, body); err != nil {
		h.cfg.Logger.WarnContext(r.Context(), "webhook rejected", "source", source, "err", err)
		writeError(w, r, http.StatusUnauthorized, "bad_signature", "the delivery's signature is missing or does not match: "+
			"check that the webhook's secret is the one the factory has for "+source, nil)
		return
	}
	if !h.webhookLimiter.Allow(source, time.Now()) {
		writeError(w, r, http.StatusTooManyRequests, "rate_limited", source+" sent more deliveries than the factory takes in a minute; send this one again later", nil)
		return
	}
	// Parse has no side effects; its error waits until the replay check.
	id, changes, parseErr := a.Parse(r, body)
	if id == "" {
		writeError(w, r, http.StatusBadRequest, "malformed_request", fmt.Sprintf("the delivery has no ID the %s adapter can read: %v", source, parseErr), nil)
		return
	}
	headers := r.Header.Clone()
	headers.Del("Authorization")
	headers.Del("Cookie")
	fresh, err := h.cfg.Work.ReceiveDelivery(r.Context(), work.Delivery{Source: source, ID: id, Headers: headers, Payload: body})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !fresh {
		h.cfg.Logger.InfoContext(r.Context(), "webhook replay", "source", source, "delivery", id)
		writeJSON(w, http.StatusOK, map[string]string{"result": "replay"})
		return
	}
	result, reason, err := h.process(r, source, id, changes, parseErr)
	switch {
	case err != nil:
		h.fail(w, r, err)
	case result == work.InboundRejected:
		writeError(w, r, http.StatusBadRequest, "malformed_request", fmt.Sprintf("the %s adapter cannot read delivery %s: %s", source, id, reason), nil)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"result": result, "reason": reason})
	}
}

// listDeliveries is GET /api/v1/adapters/deliveries: the configured adapter
// sources (plus "api") and recent stored delivery metadata, newest first.
func (h handlers) listDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := work.DeliveryFilter{
		Source: q.Get("source"),
		Result: q.Get("result"),
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			h.fail(w, r, fmt.Errorf("%w: limit must be a positive integer", work.ErrInvalid))
			return
		}
		f.Limit = n
	}
	deliveries, err := h.cfg.Work.Deliveries(r.Context(), f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if deliveries == nil {
		deliveries = []work.DeliverySummary{}
	}
	sources := make([]string, 0, len(h.adapters)+1)
	for s := range h.adapters {
		if s != apiSource {
			sources = append(sources, s)
		}
	}
	sources = append(sources, apiSource)
	slices.Sort(sources)
	writeJSON(w, http.StatusOK, map[string]any{
		"adapters":   sources,
		"deliveries": deliveries,
	})
}

// replay is POST /api/v1/adapters/{source}/deliveries/{id}/replay: a stored
// delivery parsed and applied again, after a bug fix or a crash. Its
// signature is not checked again; it was when the delivery came. Every
// outcome is a 200 that says what it was. Source "api" is a recorded call
// to the API input adapter, enqueued again (replayCall).
func (h handlers) replay(w http.ResponseWriter, r *http.Request) {
	source, id := r.PathValue("source"), r.PathValue("id")
	if source == apiSource {
		d, err := h.cfg.Work.TakeDelivery(r.Context(), source, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		h.replayCall(w, r, d)
		return
	}
	a, ok := h.adapters[source]
	if !ok {
		writeError(w, r, http.StatusServiceUnavailable, "adapter_not_configured", fmt.Sprintf("this server has no input adapter for source %q: "+
			"start it with that source's webhook secret, then replay again", source), nil)
		return
	}
	d, err := h.cfg.Work.TakeDelivery(r.Context(), source, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	stored, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/webhooks/"+source, bytes.NewReader(d.Payload))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	stored.Header = d.Headers
	_, changes, parseErr := a.Parse(stored, d.Payload)
	result, reason, err := h.process(r, source, id, changes, parseErr)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": result, "reason": reason})
}

// process applies a received delivery's changes, or rejects it for its parse
// error, and records the result. err is set only for a failure worth
// retrying, recorded as work.InboundError.
func (h handlers) process(r *http.Request, source, id string, changes []adapters.Change, parseErr error) (result, reason string, err error) {
	switch {
	case parseErr != nil:
		result, reason = work.InboundRejected, parseErr.Error()
	default:
		result, reason, err = adapters.Apply(r.Context(), h.cfg.Work, source, changes)
	}
	if err != nil {
		h.finish(r, source, id, work.InboundError, err.Error())
		return "", "", err
	}
	h.finish(r, source, id, result, reason)
	h.cfg.Logger.InfoContext(r.Context(), "webhook handled", "source", source, "delivery", id, "result", result, "reason", reason)
	return result, reason, nil
}

// finish records how a delivery ended. A failure here is logged, not
// answered: what the delivery did is already done.
func (h handlers) finish(r *http.Request, source, id, result, reason string) {
	if err := h.cfg.Work.FinishDelivery(r.Context(), source, id, result, reason); err != nil {
		h.cfg.Logger.ErrorContext(r.Context(), "record webhook result", "source", source, "delivery", id, "result", result, "err", err)
	}
}
