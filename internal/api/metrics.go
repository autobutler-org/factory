package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

// DefaultMetricsWindow is the window GET /api/v1/metrics/dora reports when
// the request sets no from.
const DefaultMetricsWindow = 30 * 24 * time.Hour

// doraMetrics is GET /api/v1/metrics/dora?repo=&from=&to=&group_by=: the
// delivery metrics of one repository over [from, to), computed from the
// database (work.Service.Metrics). to defaults to now and from to
// DefaultMetricsWindow before it; both are RFC 3339.
func (h handlers) doraMetrics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	to, err := timeParam(q.Get("to"), time.Now())
	if err != nil {
		h.fail(w, r, fmt.Errorf("%w: to: %w", work.ErrInvalid, err))
		return
	}
	from, err := timeParam(q.Get("from"), to.Add(-DefaultMetricsWindow))
	if err != nil {
		h.fail(w, r, fmt.Errorf("%w: from: %w", work.ErrInvalid, err))
		return
	}
	report, err := h.cfg.Work.Metrics(r.Context(), q.Get("repo"), from, to, q.Get("group_by"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func timeParam(v string, fallback time.Time) (time.Time, error) {
	if v == "" {
		return fallback, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not an RFC 3339 time, such as 2026-11-02T00:00:00Z", v)
	}
	return t, nil
}
