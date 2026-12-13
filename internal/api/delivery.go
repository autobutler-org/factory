package api

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

// The delivery ID prefixes of recorded deployment and change failure calls.
const (
	deploymentPrefix = "deployment"
	failurePrefix    = "failure"
)

type deploymentRequest struct {
	Repo        string     `json:"repo"`
	Environment string     `json:"environment"`
	SHA         string     `json:"sha"`
	Status      string     `json:"status"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	Source      string     `json:"source"`
	ExternalID  string     `json:"external_id"`
	ExternalURL string     `json:"external_url"`
}

type failureRequest struct {
	Repo          string     `json:"repo"`
	DeploymentID  *int64     `json:"deployment_id"`
	DetectedAt    *time.Time `json:"detected_at"`
	FixWorkItemID string     `json:"fix_work_item_id"`
	Source        string     `json:"source"`
	ExternalID    string     `json:"external_id"`
	Note          string     `json:"note"`
}

// recordDeployment is POST /api/v1/deployments, for a pipeline that does not
// use GitHub deployments: a 200 that says whether the deployment was stored.
// Like an enqueue, the call is recorded in inbound_events and checked
// against the owners allowlist.
func (h handlers) recordDeployment(w http.ResponseWriter, r *http.Request) {
	h.deliveryCall(w, r, deploymentPrefix, h.deploymentCall)
}

// recordFailure is POST /api/v1/change-failures, for an incident tool or a
// person: 201 for a new failure, 200 for one recorded before.
func (h handlers) recordFailure(w http.ResponseWriter, r *http.Request) {
	h.deliveryCall(w, r, failurePrefix, h.failureCall)
}

// deliveryCall records the call, makes it, and records how it ended.
func (h handlers) deliveryCall(w http.ResponseWriter, r *http.Request, prefix string, call func(context.Context, []byte, string) (int, any, outcome)) {
	body, id, ok := h.receiveCall(w, r, prefix)
	if !ok {
		return
	}
	status, resp, o := call(r.Context(), body, r.Header.Get("Idempotency-Key"))
	h.finishCall(r, id, []outcome{o}, false)
	if o.err != nil {
		h.fail(w, r, o.err)
		return
	}
	writeJSON(w, status, resp)
}

func (h handlers) deploymentCall(ctx context.Context, body []byte, key string) (int, any, outcome) {
	var req deploymentRequest
	if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
		return 0, nil, outcome{err: err}
	}
	in := work.DeploymentInput{
		Repo: req.Repo, Environment: req.Environment, SHA: req.SHA, Status: req.Status, StartedAt: req.StartedAt,
		FinishedAt: time.Now(), Source: cmp.Or(req.Source, apiSource), ExternalURL: req.ExternalURL,
	}
	if req.FinishedAt != nil {
		in.FinishedAt = *req.FinishedAt
	}
	var err error
	if in.ExternalID, err = externalID(req.ExternalID, key); err != nil {
		return 0, nil, outcome{err: err}
	}
	if err := h.checkTokenLimits(ctx, in.Source, []string{req.Repo}); err != nil {
		return 0, nil, outcome{err: err}
	}
	if err := h.checkRepos([]string{req.Repo}); err != nil {
		return 0, nil, outcome{err: err}
	}
	res, err := h.cfg.Work.RecordDeployment(ctx, in)
	if err != nil {
		return 0, nil, outcome{err: err}
	}
	var d any
	if res.Deployment.ID != 0 {
		d = res.Deployment
	}
	return http.StatusOK, map[string]any{"deployment": d, "changed": res.Changed, "reason": res.Reason},
		outcome{res: work.UpsertResult{Changed: res.Changed, Reason: res.Reason}}
}

func (h handlers) failureCall(ctx context.Context, body []byte, key string) (int, any, outcome) {
	var req failureRequest
	if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
		return 0, nil, outcome{err: err}
	}
	in := work.FailureInput{
		Repo: req.Repo, DeploymentID: req.DeploymentID, FixWorkItemID: req.FixWorkItemID,
		Source: cmp.Or(req.Source, apiSource), Note: req.Note,
	}
	if req.DetectedAt != nil {
		in.DetectedAt = *req.DetectedAt
	}
	var err error
	if in.ExternalID, err = externalID(req.ExternalID, key); err != nil {
		return 0, nil, outcome{err: err}
	}
	if err := h.checkTokenLimits(ctx, in.Source, []string{req.Repo}); err != nil {
		return 0, nil, outcome{err: err}
	}
	if err := h.checkRepos([]string{req.Repo}); err != nil {
		return 0, nil, outcome{err: err}
	}
	res, err := h.cfg.Work.RecordChangeFailure(ctx, in)
	if err != nil {
		return 0, nil, outcome{err: err}
	}
	status, reason := http.StatusCreated, ""
	if !res.Created {
		status, reason = http.StatusOK, "change failure already recorded"
	}
	return status, map[string]any{"change_failure": res.Failure, "created": res.Created},
		outcome{res: work.UpsertResult{Changed: res.Created, Reason: reason}}
}

// externalID is the given external ID or, without one, the Idempotency-Key,
// so a retried call records once.
func externalID(given, key string) (string, error) {
	if id := cmp.Or(given, key); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("%w: send external_id, or an Idempotency-Key header, so a retried call is recorded once", work.ErrInvalid)
}
