package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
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
	if !h.limiter.Allow(source, time.Now()) {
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
	if parseErr != nil {
		h.finish(r, source, id, work.InboundRejected, parseErr.Error())
		writeError(w, r, http.StatusBadRequest, "malformed_request", fmt.Sprintf("the %s adapter cannot read delivery %s: %v", source, id, parseErr), nil)
		return
	}
	result, reason, err := adapters.Apply(r.Context(), h.cfg.Work, source, changes)
	if err != nil {
		h.finish(r, source, id, work.InboundError, err.Error())
		h.fail(w, r, err)
		return
	}
	h.finish(r, source, id, result, reason)
	h.cfg.Logger.InfoContext(r.Context(), "webhook handled", "source", source, "delivery", id, "result", result, "reason", reason)
	writeJSON(w, http.StatusOK, map[string]string{"result": result, "reason": reason})
}

// finish records how a delivery ended. A failure here is logged, not
// answered: what the delivery did is already done.
func (h handlers) finish(r *http.Request, source, id, result, reason string) {
	if err := h.cfg.Work.FinishDelivery(r.Context(), source, id, result, reason); err != nil {
		h.cfg.Logger.ErrorContext(r.Context(), "record webhook result", "source", source, "delivery", id, "result", result, "err", err)
	}
}
