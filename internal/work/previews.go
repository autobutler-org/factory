package work

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/lease"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/jackc/pgx/v5"
)

// Preview states.
const (
	PreviewStarting = "starting"
	PreviewReady    = "ready"
	PreviewStopped  = "stopped"
	PreviewFailed   = "failed"
)

// Preview event types recorded on the item's history.
const (
	EventPreviewStarted = "preview_started"
	EventPreviewReady   = "preview_ready"
	EventPreviewStopped = "preview_stopped"
	EventPreviewFailed  = "preview_failed"
	EventPreviewOpened  = "preview_opened"
)

// DefaultPreviewTTL is how long a preview runs when neither the report nor
// the step params specify a TTL.
const DefaultPreviewTTL = 8 * time.Hour

// PreviewStageStarting and PreviewStageReady are the step stages recorded for
// a preview step. StuckSteps ignores preview steps in PreviewStageReady so
// live previews are governed by their TTL rather than StuckAfter.
const (
	PreviewStageStarting = "preview_starting"
	PreviewStageReady    = "preview_ready"
)

// Preview is the public view of a live preview server for a work item.
// PodIP is intentionally omitted so internal cluster addresses are never exposed.
type Preview struct {
	ID            string     `json:"id"`
	WorkItemID    string     `json:"work_item_id"`
	StepID        string     `json:"step_id"`
	Repo          string     `json:"repo"`
	Branch        string     `json:"branch"`
	CommitSHA     string     `json:"commit_sha"`
	PodName       string     `json:"pod_name"`
	Port          int32      `json:"port"`
	URL           string     `json:"url"`
	State         string     `json:"state"`
	StopReason    string     `json:"stop_reason"`
	CreatedAt     time.Time  `json:"created_at"`
	ReadyAt       *time.Time `json:"ready_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
	StoppedAt     *time.Time `json:"stopped_at"`
	FirstOpenedBy string     `json:"first_opened_by"`
	FirstOpenedAt *time.Time `json:"first_opened_at"`
}

func previewFromDB(p db.WorkPreview) Preview {
	return Preview{
		ID:            p.ID,
		WorkItemID:    p.WorkItemID,
		StepID:        p.StepID,
		Repo:          p.Repo,
		Branch:        p.Branch,
		CommitSHA:     p.CommitSha,
		PodName:       p.PodName,
		Port:          p.Port,
		URL:           p.Url,
		State:         p.State,
		StopReason:    p.StopReason,
		CreatedAt:     p.CreatedAt,
		ReadyAt:       p.ReadyAt,
		ExpiresAt:     p.ExpiresAt,
		StoppedAt:     p.StoppedAt,
		FirstOpenedBy: p.FirstOpenedBy,
		FirstOpenedAt: p.FirstOpenedAt,
	}
}

// PreviewReportInput is what a worker reports while starting or serving a preview step.
type PreviewReportInput struct {
	Port      int
	Branch    string
	CommitSHA string
	State     string
	TTL       time.Duration
}

func (in PreviewReportInput) validate() error {
	if in.Port < 1024 || in.Port > 65535 {
		return fmt.Errorf("%w: preview port %d must be between 1024 and 65535", ErrInvalid, in.Port)
	}
	if in.State != PreviewStarting && in.State != PreviewReady {
		return fmt.Errorf("%w: preview state must be %q or %q, not %q", ErrInvalid, PreviewStarting, PreviewReady, in.State)
	}
	if in.TTL < 0 {
		return fmt.Errorf("%w: preview ttl must not be negative", ErrInvalid)
	}
	return nil
}

// WithMaxPreviewTTL returns a copy of s that caps preview TTLs at d.
func (s *Service) WithMaxPreviewTTL(d time.Duration) *Service {
	out := *s
	out.maxPreviewTTL = d
	return &out
}

func previewURL(podName, previewDomain string) string {
	domain := strings.TrimPrefix(strings.TrimSpace(previewDomain), ".")
	if podName == "" || domain == "" {
		return ""
	}
	return "https://" + podName + "." + domain
}

type previewStepParams struct {
	Repo string `json:"repo"`
	TTL  string `json:"ttl"`
}

func parsePreviewStepParams(raw json.RawMessage) previewStepParams {
	var p previewStepParams
	_ = json.Unmarshal(raw, &p)
	return p
}

// ReportPreview records or updates a preview for a running preview step held by
// workerID. Pod name and IP come from the server-verified worker_credentials
// row (or fall back to the worker name and 127.0.0.1 for local non-cluster
// workers).
func (s *Service) ReportPreview(ctx context.Context, stepID, workerID string, in PreviewReportInput, previewDomain string) (Preview, error) {
	if err := in.validate(); err != nil {
		return Preview{}, err
	}
	var out Preview
	err := s.inTx(ctx, func(q *db.Queries) error {
		item, step, _, err := lockStep(ctx, q, stepID)
		if err != nil {
			return err
		}
		live, err := q.StepLeaseLive(ctx, stepID)
		if err != nil {
			return fmt.Errorf("read lease: %w", err)
		}
		if err := lease.Check(step.ClaimedBy, workerID, live); err != nil {
			return fmt.Errorf("step %s, worker %s: %w", stepID, workerID, err)
		}
		if step.Kind != plan.Preview {
			return fmt.Errorf("%w: step %s is %s, not %s", ErrInvalid, step.Key, step.Kind, plan.Preview)
		}
		params := parsePreviewStepParams(step.Params)
		if params.Repo == "" {
			return fmt.Errorf("%w: preview step %s has no repo param", ErrInvalid, step.Key)
		}

		var podName, podIP string
		cred, err := q.WorkerCredentialByWorkerID(ctx, workerID)
		switch {
		case err == nil:
			podName, podIP = cred.PodName, cred.PodIp
		case errors.Is(err, pgx.ErrNoRows):
			w, wErr := q.GetWorker(ctx, workerID)
			if wErr != nil {
				return fmt.Errorf("read worker %s: %w", workerID, wErr)
			}
			podName, podIP = w.Name, "127.0.0.1"
		default:
			return fmt.Errorf("read worker credential: %w", err)
		}
		if podName == "" {
			w, wErr := q.GetWorker(ctx, workerID)
			if wErr != nil {
				return fmt.Errorf("read worker %s: %w", workerID, wErr)
			}
			podName = w.Name
		}

		ttl := in.TTL
		if ttl == 0 && params.TTL != "" {
			if parsed, pErr := time.ParseDuration(params.TTL); pErr == nil && parsed > 0 {
				ttl = parsed
			}
		}
		if ttl == 0 {
			ttl = DefaultPreviewTTL
		}
		if s.maxPreviewTTL > 0 && ttl > s.maxPreviewTTL {
			ttl = s.maxPreviewTTL
		}
		expiresAt := time.Now().UTC().Add(ttl)

		row, err := q.UpsertPreview(ctx, db.UpsertPreviewParams{
			WorkItemID: item.ID,
			StepID:     step.ID,
			Repo:       params.Repo,
			Branch:     in.Branch,
			CommitSha:  in.CommitSHA,
			PodName:    podName,
			PodIp:      podIP,
			Port:       int32(in.Port),
			Url:        previewURL(podName, previewDomain),
			State:      in.State,
			ExpiresAt:  expiresAt,
		})
		if err != nil {
			return fmt.Errorf("upsert preview: %w", err)
		}
		stage := PreviewStageStarting
		eventType := EventPreviewStarted
		if in.State == PreviewReady {
			stage = PreviewStageReady
			eventType = EventPreviewReady
		}
		if _, err := q.SetStepStage(ctx, db.SetStepStageParams{ID: step.ID, Stage: stage}); err != nil {
			return fmt.Errorf("set preview stage: %w", err)
		}
		actor := Actor{Kind: ActorWorker, ID: workerID}
		if _, err := writeEvent(ctx, q, item.ID, actor, eventType, "", "", map[string]any{
			"preview_id": row.ID,
			"step_id":    step.ID,
			"repo":       row.Repo,
			"pod_name":   row.PodName,
			"port":       row.Port,
			"url":        row.Url,
			"branch":     row.Branch,
			"commit_sha": row.CommitSha,
		}); err != nil {
			return err
		}
		out = previewFromDB(row)
		return nil
	})
	return out, err
}

// Previews returns the previews recorded for a work item, newest first.
func (s *Service) Previews(ctx context.Context, itemID string) ([]Preview, error) {
	if _, err := s.Get(ctx, itemID); err != nil {
		return nil, err
	}
	rows, err := db.New(s.pool).ListPreviewsByWorkItem(ctx, itemID)
	if err != nil {
		return nil, fmt.Errorf("list previews: %w", err)
	}
	out := make([]Preview, len(rows))
	for i, r := range rows {
		out[i] = previewFromDB(r)
	}
	return out, nil
}

// StartPreview stops any currently active preview for (itemID, repo) and resets
// the item's preview step to ready so the launcher starts a fresh preview sandbox.
func (s *Service) StartPreview(ctx context.Context, itemID, repo string, actor Actor) (db.WorkStep, error) {
	var out db.WorkStep
	err := s.inTx(ctx, func(q *db.Queries) error {
		item, err := q.GetItemForUpdate(ctx, itemID)
		if err != nil {
			return notFound(err, "work item "+itemID)
		}
		if !active(item.State) {
			return fmt.Errorf("%w: work item %s is %s; previews can only be started while work is in_review or in_progress", ErrInvalid, itemID, item.State)
		}
		graph, err := q.CurrentGraph(ctx, item.ID)
		if err != nil {
			return notFound(err, "active step graph for work item "+itemID)
		}
		steps, err := q.ListPreviewSteps(ctx, graph.ID)
		if err != nil {
			return fmt.Errorf("list preview steps: %w", err)
		}
		if len(steps) == 0 {
			return fmt.Errorf("%w: no preview is configured for work item %s", ErrNotFound, itemID)
		}
		var target db.WorkStep
		var targetRepo string
		if repo == "" {
			if len(steps) > 1 {
				repos := make([]string, 0, len(steps))
				for _, st := range steps {
					repos = append(repos, parsePreviewStepParams(st.Params).Repo)
				}
				return fmt.Errorf("%w: work item %s has previews for multiple repositories (%s); specify repo", ErrInvalid, itemID, strings.Join(repos, ", "))
			}
			target = steps[0]
			targetRepo = parsePreviewStepParams(target.Params).Repo
		} else {
			found := false
			for _, st := range steps {
				r := parsePreviewStepParams(st.Params).Repo
				if strings.EqualFold(r, repo) {
					target = st
					targetRepo = r
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%w: no preview is configured for repository %q on work item %s", ErrNotFound, repo, itemID)
			}
		}
		if target.State == plan.Pending {
			return fmt.Errorf("%w: preview for %s cannot start until its pull request is open", ErrInvalid, targetRepo)
		}
		if _, err := stopRepoPreviews(ctx, q, item.ID, targetRepo, "restarted", actor, false); err != nil {
			return err
		}
		out, err = q.ResetPreviewStep(ctx, target.ID)
		if err != nil {
			return fmt.Errorf("reset preview step: %w", err)
		}
		return nil
	})
	return out, err
}

// StopPreview stops active previews for itemID (or just repo when repo != ""),
// cancels their running preview steps, and records preview_stopped events.
func (s *Service) StopPreview(ctx context.Context, itemID, repo, reason string, actor Actor) ([]Preview, error) {
	reason = cmp.Or(strings.TrimSpace(reason), "stopped")
	var out []Preview
	err := s.inTx(ctx, func(q *db.Queries) error {
		item, err := q.GetItemForUpdate(ctx, itemID)
		if err != nil {
			return notFound(err, "work item "+itemID)
		}
		var stopped []db.WorkPreview
		if repo != "" {
			stopped, err = stopRepoPreviews(ctx, q, item.ID, repo, reason, actor, true)
		} else {
			stopped, err = stopItemPreviews(ctx, q, item.ID, reason, actor, true)
		}
		if err != nil {
			return err
		}
		out = make([]Preview, len(stopped))
		for i, p := range stopped {
			out[i] = previewFromDB(p)
		}
		return nil
	})
	return out, err
}

func stopRepoPreviews(ctx context.Context, q *db.Queries, itemID, repo, reason string, actor Actor, cancelStep bool) ([]db.WorkPreview, error) {
	stopped, err := q.StopActivePreviewsForItemRepo(ctx, db.StopActivePreviewsForItemRepoParams{
		WorkItemID: itemID,
		Repo:       repo,
		StopReason: reason,
	})
	if err != nil {
		return nil, fmt.Errorf("stop previews for %s: %w", repo, err)
	}
	if err := recordStoppedPreviews(ctx, q, itemID, stopped, reason, actor, cancelStep); err != nil {
		return nil, err
	}
	if cancelStep {
		if err := cancelPreviewSteps(ctx, q, itemID, repo); err != nil {
			return nil, err
		}
	}
	return stopped, nil
}

func stopItemPreviews(ctx context.Context, q *db.Queries, itemID, reason string, actor Actor, cancelStep bool) ([]db.WorkPreview, error) {
	stopped, err := q.StopActivePreviewsForItem(ctx, db.StopActivePreviewsForItemParams{
		WorkItemID: itemID,
		StopReason: reason,
	})
	if err != nil {
		return nil, fmt.Errorf("stop previews: %w", err)
	}
	if err := recordStoppedPreviews(ctx, q, itemID, stopped, reason, actor, cancelStep); err != nil {
		return nil, err
	}
	if cancelStep {
		if err := cancelPreviewSteps(ctx, q, itemID, ""); err != nil {
			return nil, err
		}
	}
	return stopped, nil
}

func recordStoppedPreviews(ctx context.Context, q *db.Queries, itemID string, stopped []db.WorkPreview, reason string, actor Actor, cancelStep bool) error {
	for _, p := range stopped {
		if cancelStep {
			if _, err := q.CancelStep(ctx, p.StepID); err != nil {
				return fmt.Errorf("cancel preview step %s: %w", p.StepID, err)
			}
		}
		if _, err := writeEvent(ctx, q, itemID, actor, EventPreviewStopped, "", "", map[string]any{
			"preview_id": p.ID,
			"step_id":    p.StepID,
			"repo":       p.Repo,
			"pod_name":   p.PodName,
			"reason":     reason,
		}); err != nil {
			return err
		}
	}
	return nil
}

func cancelPreviewSteps(ctx context.Context, q *db.Queries, itemID, repo string) error {
	graph, err := q.CurrentGraph(ctx, itemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read current graph: %w", err)
	}
	steps, err := q.ListPreviewSteps(ctx, graph.ID)
	if err != nil {
		return fmt.Errorf("list preview steps: %w", err)
	}
	for _, st := range steps {
		if repo != "" && !strings.EqualFold(parsePreviewStepParams(st.Params).Repo, repo) {
			continue
		}
		if st.State == plan.Ready || st.State == plan.Running {
			if _, err := q.CancelStep(ctx, st.ID); err != nil {
				return fmt.Errorf("cancel preview step %s: %w", st.ID, err)
			}
		}
	}
	return nil
}

// failPreviewStep fails only the preview step and any active preview rows for
// it. A preview failure never fails the work item or cancels sibling steps.
func failPreviewStep(ctx context.Context, q *db.Queries, item db.WorkItem, step db.WorkStep, result json.RawMessage, reason string, actor Actor) (db.WorkStep, error) {
	step, err := q.FinishStep(ctx, db.FinishStepParams{ID: step.ID, State: plan.Failed, Result: result})
	if err != nil {
		return db.WorkStep{}, fmt.Errorf("fail preview step: %w", err)
	}
	failed, err := q.FailPreviewByStep(ctx, db.FailPreviewByStepParams{StepID: step.ID, StopReason: reason})
	if err != nil {
		return db.WorkStep{}, fmt.Errorf("fail preview rows: %w", err)
	}
	if len(failed) == 0 {
		if _, err := writeEvent(ctx, q, item.ID, actor, EventPreviewFailed, "", "", stepPayload(step, map[string]any{
			"repo":   parsePreviewStepParams(step.Params).Repo,
			"reason": reason,
		})); err != nil {
			return db.WorkStep{}, err
		}
		return step, nil
	}
	for _, p := range failed {
		if _, err := writeEvent(ctx, q, item.ID, actor, EventPreviewFailed, "", "", map[string]any{
			"preview_id": p.ID,
			"step_id":    step.ID,
			"repo":       p.Repo,
			"pod_name":   p.PodName,
			"reason":     reason,
		}); err != nil {
			return db.WorkStep{}, err
		}
	}
	return step, nil
}
