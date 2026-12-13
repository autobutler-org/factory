package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

// decodeOptional decodes an optional JSON object body into v. An empty or
// whitespace-only body leaves v at its zero value.
func decodeOptional(r *http.Request, v any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return decodeJSON(bytes.NewReader(raw), v)
}

// listPreviews is GET /api/v1/work/{id}/previews.
func (h handlers) listPreviews(w http.ResponseWriter, r *http.Request) {
	previews, err := h.cfg.Work.Previews(r.Context(), r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"previews": previews})
}

// startPreview is POST /api/v1/work/{id}/previews/start.
func (h handlers) startPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo string `json:"repo"`
	}
	if err := decodeOptional(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	step, err := h.cfg.Work.StartPreview(r.Context(), r.PathValue("id"), strings.TrimSpace(req.Repo), actor(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"step": step})
}

// stopPreview is POST /api/v1/work/{id}/previews/stop.
func (h handlers) stopPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo   string `json:"repo"`
		Reason string `json:"reason"`
	}
	if err := decodeOptional(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	stopped, err := h.cfg.Work.StopPreview(r.Context(), r.PathValue("id"), strings.TrimSpace(req.Repo), req.Reason, actor(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped})
}

// reportPreview is POST /api/v1/steps/{id}/preview: a worker reports that its
// preview step is starting or ready.
func (h handlers) reportPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkerID  string `json:"worker_id"`
		Port      int    `json:"port"`
		Branch    string `json:"branch"`
		CommitSHA string `json:"commit_sha"`
		State     string `json:"state"`
		TTL       string `json:"ttl"`
	}
	if err := decode(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	if !h.actAs(w, r, req.WorkerID) {
		return
	}
	var ttl time.Duration
	if raw := strings.TrimSpace(req.TTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			h.fail(w, r, fmt.Errorf("%w: ttl %q must be a positive Go duration", work.ErrInvalid, req.TTL))
			return
		}
		ttl = d
	}
	p, err := h.cfg.Work.ReportPreview(r.Context(), r.PathValue("id"), req.WorkerID, work.PreviewReportInput{
		Port:      req.Port,
		Branch:    req.Branch,
		CommitSHA: req.CommitSHA,
		State:     req.State,
		TTL:       ttl,
	}, h.cfg.PreviewDomain)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}
