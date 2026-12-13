package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/work"
)

// apiSource is the inbound_events source of calls to the API input adapter.
const apiSource = "api"

// MaxBatch is how many items one POST /api/v1/work:batch may enqueue.
const MaxBatch = 100

type enqueueRequest struct {
	// Ref is a tracker URL, for an enqueue by reference: the item's source,
	// identity, title, body, URL and repos then come from the tracker.
	Ref         string   `json:"ref"`
	Source      string   `json:"source"`
	ExternalID  string   `json:"external_id"`
	ExternalURL string   `json:"external_url"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	Repos       []string `json:"repos"`
	State       string   `json:"state"`
	Priority    int32    `json:"priority"`
	BlockedBy   []string `json:"blocked_by"`
	Requires    []string `json:"requires"`
	// Kind is feature, fix or chore; a fix may name the output it repairs.
	Kind          string `json:"kind"`
	FixesOutputID *int64 `json:"fixes_output_id"`
}

// outcome is how one enqueued item ended: what the work service did, or
// why it could not.
type outcome struct {
	res work.UpsertResult
	err error
}

// enqueue is POST /api/v1/work, one item by value: 201 for a new item, 200
// for an existing one. The call is recorded in inbound_events.
func (h handlers) enqueue(w http.ResponseWriter, r *http.Request) {
	body, id, ok := h.receiveCall(w, r, "work")
	if !ok {
		return
	}
	o := h.enqueueItem(r.Context(), body, r.Header.Get("Idempotency-Key"))
	h.finishCall(r, id, []outcome{o}, false)
	if o.err != nil {
		h.fail(w, r, o.err)
		return
	}
	status := http.StatusOK
	if o.res.Created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/work/"+o.res.Item.ID)
	}
	writeJSON(w, status, enqueued(o.res))
}

// enqueueBatch is POST /api/v1/work:batch: up to MaxBatch items, each made
// on its own, so an invalid one does not stop the rest. The answer is a 200
// with a result per item, by index; the batch itself is refused only when
// it cannot be read or holds no items or too many. The call is recorded in
// inbound_events once.
func (h handlers) enqueueBatch(w http.ResponseWriter, r *http.Request) {
	body, id, ok := h.receiveCall(w, r, "batch")
	if !ok {
		return
	}
	outcomes, err := h.enqueueItems(r.Context(), body, r.Header.Get("Idempotency-Key"))
	if err != nil {
		h.finishCall(r, id, []outcome{{err: err}}, false)
		h.fail(w, r, err)
		return
	}
	h.finishCall(r, id, outcomes, true)
	results := make([]map[string]any, len(outcomes))
	for i, o := range outcomes {
		if o.err != nil {
			status, code, message, extra := classify(o.err)
			if status == http.StatusInternalServerError {
				h.cfg.Logger.ErrorContext(r.Context(), "batch item failed", "delivery", id, "index", i, "err", o.err)
			}
			e := map[string]any{"code": code, "message": message}
			for k, v := range extra {
				e[k] = v
			}
			results[i] = map[string]any{"index": i, "status": status, "error": e}
			continue
		}
		results[i] = enqueued(o.res)
		results[i]["index"] = i
		results[i]["status"] = http.StatusOK
		if o.res.Created {
			results[i]["status"] = http.StatusCreated
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func enqueued(res work.UpsertResult) map[string]any {
	return map[string]any{"item": res.Item, "created": res.Created, "changed": res.Changed, "reason": res.Reason}
}

// enqueueItems makes each item of a batch body. With an idempotency key,
// item i is made with key "<key>/<i>", so a retried batch finds the items
// the first one made.
func (h handlers) enqueueItems(ctx context.Context, body []byte, key string) ([]outcome, error) {
	var req struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
		return nil, err
	}
	if len(req.Items) == 0 || len(req.Items) > MaxBatch {
		return nil, fmt.Errorf("%w: a batch holds 1 to %d items, not %d; split it", work.ErrInvalid, MaxBatch, len(req.Items))
	}
	outcomes := make([]outcome, len(req.Items))
	for i, raw := range req.Items {
		itemKey := ""
		if key != "" {
			itemKey = fmt.Sprintf("%s/%d", key, i)
		}
		outcomes[i] = h.enqueueItem(ctx, raw, itemKey)
	}
	return outcomes, nil
}

// enqueueItem decodes one item, resolves it when it is a reference, checks
// the caller's token limits and the server's repo allowlist, and upserts it.
func (h handlers) enqueueItem(ctx context.Context, raw []byte, key string) outcome {
	var req enqueueRequest
	if err := decodeJSON(bytes.NewReader(raw), &req); err != nil {
		return outcome{err: err}
	}
	in := work.NewItem{
		Source: req.Source, ExternalID: req.ExternalID, ExternalURL: req.ExternalURL, IdempotencyKey: key,
		Title: req.Title, Body: req.Body, Repos: req.Repos, State: req.State, Priority: req.Priority,
		BlockedBy: req.BlockedBy, Requires: req.Requires, Kind: req.Kind, FixesOutputID: req.FixesOutputID,
	}
	if req.Ref != "" {
		var err error
		if in, err = h.resolve(ctx, req, in); err != nil {
			return outcome{err: err}
		}
	}
	if err := h.checkTokenLimits(ctx, in.Source, in.Repos); err != nil {
		return outcome{err: err}
	}
	if err := h.checkRepos(in.Repos); err != nil {
		return outcome{err: err}
	}
	res, err := h.cfg.Work.Upsert(ctx, in, ctxActor(ctx))
	// An unknown blocked_by is a problem with the request, not a missing route.
	if errors.Is(err, work.ErrNotFound) {
		err = fmt.Errorf("%w: blocked_by: %w", work.ErrInvalid, err)
	}
	return outcome{res: res, err: err}
}

// resolve fills in from the tracker item req.Ref names, through the first
// of Config.Resolvers that takes it. The fields the tracker fills may not be
// given with a reference.
func (h handlers) resolve(ctx context.Context, req enqueueRequest, in work.NewItem) (work.NewItem, error) {
	given := []string{}
	for name, set := range map[string]bool{
		"source": req.Source != "", "external_id": req.ExternalID != "", "external_url": req.ExternalURL != "",
		"title": req.Title != "", "body": req.Body != "", "repos": req.Repos != nil,
	} {
		if set {
			given = append(given, name)
		}
	}
	if len(given) > 0 {
		slices.Sort(given)
		return in, fmt.Errorf("%w: ref fills %s from the tracker; drop them, or enqueue by value without ref", work.ErrInvalid, strings.Join(given, ", "))
	}
	if len(h.cfg.Resolvers) == 0 {
		return in, fmt.Errorf("%w: ref %q: this server resolves no references; an operator turns GitHub issue references on with --github-app-id", work.ErrInvalid, req.Ref)
	}
	forms := make([]string, 0, len(h.cfg.Resolvers))
	for _, r := range h.cfg.Resolvers {
		c, err := r.Resolve(ctx, req.Ref)
		if errors.Is(err, adapters.ErrUnknownRef) {
			forms = append(forms, r.RefForm())
			continue
		}
		if err != nil {
			return in, fmt.Errorf("ref %q: %w", req.Ref, err)
		}
		in.Source, in.ExternalID, in.ExternalURL = r.Source(), c.ExternalID, c.ExternalURL
		in.Title, in.Body, in.Repos = c.Title, c.Body, c.Repos
		return in, nil
	}
	return in, fmt.Errorf("%w: ref %q is not a reference this server takes; use one of: %s", work.ErrInvalid, req.Ref, strings.Join(forms, ", "))
}

// checkRepos refuses a repository whose owner is not in Config.RepoOwners.
func (h handlers) checkRepos(repos []string) error {
	if len(h.cfg.RepoOwners) == 0 {
		return nil
	}
	for _, repo := range repos {
		owner, _, ok := strings.Cut(repo, "/")
		if !ok || !slices.ContainsFunc(h.cfg.RepoOwners, func(o string) bool { return strings.EqualFold(o, owner) }) {
			return fmt.Errorf("%w: repos: %q is not owner/name for an owner this server takes work for (%s); "+
				"an operator adds an owner with --github-webhook-orgs", work.ErrInvalid, repo, strings.Join(h.cfg.RepoOwners, ", "))
		}
	}
	return nil
}

// receiveCall reads the body and records the call in inbound_events under a
// new delivery ID, prefix-<random>, before it is applied. It answers the
// request itself and returns false when it cannot.
func (h handlers) receiveCall(w http.ResponseWriter, r *http.Request, prefix string) (body []byte, id string, ok bool) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			err = fmt.Errorf("%w: read the request: %w", errMalformed, err)
		}
		h.fail(w, r, err)
		return nil, "", false
	}
	raw := make([]byte, 8)
	_, _ = rand.Read(raw)
	id = prefix + "-" + hex.EncodeToString(raw)
	headers := r.Header.Clone()
	headers.Del("Authorization")
	headers.Del("Cookie")
	who := actor(r)
	if _, err := h.cfg.Work.ReceiveDelivery(r.Context(), work.Delivery{
		Source: apiSource, ID: id, Headers: headers, Payload: body, Actor: who.Kind + "/" + who.ID,
	}); err != nil {
		h.fail(w, r, err)
		return nil, "", false
	}
	return body, id, true
}

// replayCall applies a recorded API call again, as the replay route does a
// webhook delivery, with the Idempotency-Key it was sent with.
func (h handlers) replayCall(w http.ResponseWriter, r *http.Request, d work.Delivery) {
	key := http.Header(d.Headers).Get("Idempotency-Key")
	var outcomes []outcome
	batch := strings.HasPrefix(d.ID, "batch-")
	switch {
	case strings.HasPrefix(d.ID, deploymentPrefix+"-"):
		_, _, o := h.deploymentCall(r.Context(), d.Payload, key)
		outcomes = []outcome{o}
	case strings.HasPrefix(d.ID, failurePrefix+"-"):
		_, _, o := h.failureCall(r.Context(), d.Payload, key)
		outcomes = []outcome{o}
	case batch:
		var err error
		if outcomes, err = h.enqueueItems(r.Context(), d.Payload, key); err != nil {
			outcomes, batch = []outcome{{err: err}}, false
		}
	default:
		outcomes = []outcome{h.enqueueItem(r.Context(), d.Payload, key)}
	}
	result, reason := h.finishCall(r, d.ID, outcomes, batch)
	writeJSON(w, http.StatusOK, map[string]string{"result": result, "reason": reason})
}

// finishCall records how a call ended and returns it: error when any item
// failed in the server, applied when any item was created or changed,
// rejected when every item was refused, and ignored otherwise. The reasons
// name each item that did nothing, by index in a batch.
func (h handlers) finishCall(r *http.Request, id string, outcomes []outcome, batch bool) (result, reason string) {
	var reasons []string
	failed, applied, rejected := false, false, 0
	for i, o := range outcomes {
		why := o.res.Reason
		switch {
		case o.err != nil:
			why = o.err.Error()
			if status, _, _, _ := classify(o.err); status == http.StatusInternalServerError {
				failed = true
			} else {
				rejected++
			}
		case o.res.Changed:
			applied = true
		}
		if why != "" && batch {
			why = fmt.Sprintf("item %d: %s", i, why)
		}
		if why != "" {
			reasons = append(reasons, why)
		}
	}
	switch {
	case failed:
		result = work.InboundError
	case applied:
		result = work.InboundApplied
	case rejected == len(outcomes):
		result = work.InboundRejected
	default:
		result = work.InboundIgnored
	}
	reason = strings.Join(reasons, "; ")
	h.finish(r, apiSource, id, result, reason)
	h.cfg.Logger.InfoContext(r.Context(), "api call handled", "delivery", id, "result", result, "reason", reason)
	return result, reason
}
