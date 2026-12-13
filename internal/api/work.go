package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/autobutler-org/factory/internal/work"
)

func (h handlers) listWork(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := work.Filter{State: q.Get("state"), Source: q.Get("source"), Repo: q.Get("repo"), ClaimedBy: q.Get("claimed_by"), Cursor: q.Get("cursor")}
	switch mine := q.Get("mine"); mine {
	case "", "false":
	case "true":
		if f.ClaimedBy != "" {
			h.fail(w, r, fmt.Errorf("%w: use mine or claimed_by, not both", work.ErrInvalid))
			return
		}
		f.ClaimedByPrincipal = caller(r).Name
	default:
		h.fail(w, r, fmt.Errorf("%w: mine must be true or false, not %q", work.ErrInvalid, mine))
		return
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			h.fail(w, r, fmt.Errorf("%w: limit must be a positive integer", work.ErrInvalid))
			return
		}
		f.Limit = n
	}
	items, next, err := h.cfg.Work.List(r.Context(), f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// getWork is GET /api/v1/work/{id}: the item and the moves it may make now,
// so a client offers only those.
func (h handlers) getWork(w http.ResponseWriter, r *http.Request) {
	item, err := h.cfg.Work.Detail(r.Context(), r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h handlers) patchWork(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title    *string `json:"title"`
		Body     *string `json:"body"`
		Priority *int32  `json:"priority"`
	}
	if err := decode(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	item, err := h.cfg.Work.Patch(r.Context(), r.PathValue("id"), work.Patch{Title: req.Title, Body: req.Body, Priority: req.Priority}, actor(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h handlers) transition(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To     string `json:"to"`
		Reason string `json:"reason"`
	}
	if err := decode(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	item, err := h.cfg.Work.Transition(r.Context(), r.PathValue("id"), req.To, req.Reason, actor(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h handlers) events(w http.ResponseWriter, r *http.Request) {
	events, err := h.cfg.Work.Events(r.Context(), r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h handlers) outputs(w http.ResponseWriter, r *http.Request) {
	outputs, err := h.cfg.Work.Outputs(r.Context(), r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"outputs": outputs})
}

func (h handlers) putDependency(w http.ResponseWriter, r *http.Request) {
	if err := h.cfg.Work.AddDependency(r.Context(), r.PathValue("id"), r.PathValue("blocked_by_id"), actor(r)); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h handlers) deleteDependency(w http.ResponseWriter, r *http.Request) {
	if err := h.cfg.Work.RemoveDependency(r.Context(), r.PathValue("id"), r.PathValue("blocked_by_id"), actor(r)); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
