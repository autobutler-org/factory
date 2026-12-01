package work

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/dora"
	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/jackc/pgx/v5"
)

// Deployment statuses.
const (
	DeploySuccess = "success"
	DeployFailure = "failure"
)

// Work item kinds.
const (
	KindFeature = "feature"
	KindFix     = "fix"
	KindChore   = "chore"
)

// FactorySource is the source of the change failures the factory records
// itself, for a fix item.
const FactorySource = "factory"

// DeploymentInput is a deployment as its source reports it. FinishedAt is
// when it succeeded or failed.
type DeploymentInput struct {
	Repo        string
	Environment string
	SHA         string
	Status      string
	StartedAt   *time.Time
	FinishedAt  time.Time
	Source      string
	ExternalID  string
	ExternalURL string
}

func (in DeploymentInput) validate() error {
	switch {
	case in.Repo == "":
		return fmt.Errorf("%w: a deployment's repo is required", ErrInvalid)
	case in.Environment == "":
		return fmt.Errorf("%w: a deployment's environment is required", ErrInvalid)
	case in.Status != DeploySuccess && in.Status != DeployFailure:
		return fmt.Errorf("%w: a deployment's status must be success or failure, not %q", ErrInvalid, in.Status)
	case in.FinishedAt.IsZero():
		return fmt.Errorf("%w: a deployment's finished_at is required", ErrInvalid)
	case in.StartedAt != nil && in.StartedAt.After(in.FinishedAt):
		return fmt.Errorf("%w: a deployment cannot start after it finished", ErrInvalid)
	case in.Source == "" || in.ExternalID == "":
		return fmt.Errorf("%w: a deployment's source and external_id are required; they make recording it again a no-op", ErrInvalid)
	}
	return nil
}

// DeploymentResult is what RecordDeployment did. Changed is false, with
// Reason, when it stored nothing new.
type DeploymentResult struct {
	Deployment db.Deployment
	Changed    bool
	Reason     string
}

// RecordDeployment stores a production deployment, or a later status of one
// it stored. A deployment to an environment the repository does not count
// as production is not stored (ProductionEnvironments). A successful one is
// given every merged output of its repository that no earlier deployment
// shipped, and resolves the failures it recovers; a failed one records a
// change failure that blames it. Reporting the same status twice changes
// nothing.
func (s *Service) RecordDeployment(ctx context.Context, in DeploymentInput) (DeploymentResult, error) {
	if err := in.validate(); err != nil {
		return DeploymentResult{}, err
	}
	production, err := s.ProductionEnvironments(ctx, in.Repo)
	if err != nil {
		return DeploymentResult{}, err
	}
	if !slices.Contains(production, in.Environment) {
		return DeploymentResult{Reason: fmt.Sprintf("environment %q is not production for %s (production: %s); "+
			"set [delivery] production_environments in its %s to count it", in.Environment, in.Repo, strings.Join(production, ", "), repoconfig.Path)}, nil
	}
	var res DeploymentResult
	err = s.inTx(ctx, func(q *db.Queries) error {
		if err := q.LockRepoDelivery(ctx, in.Repo); err != nil {
			return fmt.Errorf("lock %s's deliveries: %w", in.Repo, err)
		}
		d, err := q.UpsertDeployment(ctx, db.UpsertDeploymentParams{
			Repo: in.Repo, Environment: in.Environment, Sha: in.SHA, Status: in.Status, StartedAt: in.StartedAt,
			FinishedAt: in.FinishedAt, Source: in.Source, ExternalID: in.ExternalID, ExternalUrl: in.ExternalURL,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			d, err = q.GetDeploymentBySource(ctx, db.GetDeploymentBySourceParams{Source: in.Source, ExternalID: in.ExternalID})
			res = DeploymentResult{Deployment: d, Reason: "deployment already recorded as " + d.Status}
			return err
		}
		if err != nil {
			return fmt.Errorf("record deployment: %w", err)
		}
		if d.Repo != in.Repo {
			return fmt.Errorf("%w: deployment %s/%s is recorded for %s, not %s", ErrInvalid, in.Source, in.ExternalID, d.Repo, in.Repo)
		}
		res = DeploymentResult{Deployment: d, Changed: true}
		if d.Status == DeploySuccess {
			at := db.AttributeOutputsParams{DeploymentID: d.ID, Repo: d.Repo, FinishedAt: d.FinishedAt}
			if err := q.AttributeOutputs(ctx, at); err != nil {
				return fmt.Errorf("attribute outputs: %w", err)
			}
			if err := q.ResolveFailures(ctx, db.ResolveFailuresParams{FinishedAt: d.FinishedAt, DeploymentID: d.ID, Repo: d.Repo}); err != nil {
				return fmt.Errorf("resolve failures: %w", err)
			}
			return nil
		}
		_, _, err = recordFailure(ctx, q, db.InsertChangeFailureParams{
			Repo: d.Repo, DeploymentID: &d.ID, DetectedAt: d.FinishedAt, Source: d.Source,
			ExternalID: "deployment:" + d.ExternalID, Note: "the deployment to " + d.Environment + " reported failure",
		})
		return err
	})
	return res, err
}

// ProductionEnvironments returns the environments whose deployments count
// as production for repo: its config's [delivery] production_environments,
// or repoconfig.DefaultProductionEnvironments when the server reads no
// configs or the repository has none.
func (s *Service) ProductionEnvironments(ctx context.Context, repo string) ([]string, error) {
	if s.configs == nil {
		return repoconfig.DefaultProductionEnvironments(), nil
	}
	cfg, _, err := s.configs.read(ctx, repo)
	switch {
	case errors.Is(err, codehost.ErrFileNotFound):
		return repoconfig.DefaultProductionEnvironments(), nil
	case errors.Is(err, ErrBadRepoConfig):
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, repo, err)
	case err != nil:
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	return cfg.ProductionEnvironments, nil
}

// attributeLate gives a merged output to the deployment that shipped it
// when that deployment was recorded first: the output merged at or before
// a successful production deployment finished but was seen merged after.
// That deployment may now resolve a failure whose fix the output is. The
// caller holds the output's item row.
func attributeLate(ctx context.Context, q *db.Queries, o db.WorkOutput) error {
	if o.MergedAt == nil {
		return nil
	}
	if err := q.LockRepoDelivery(ctx, o.Repo); err != nil {
		return fmt.Errorf("lock %s's deliveries: %w", o.Repo, err)
	}
	d, err := q.FirstDeploymentAfter(ctx, db.FirstDeploymentAfterParams{Repo: o.Repo, At: *o.MergedAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find the deployment of output %d: %w", o.ID, err)
	}
	if err := q.AttributeOutputs(ctx, db.AttributeOutputsParams{DeploymentID: d.ID, Repo: d.Repo, FinishedAt: d.FinishedAt}); err != nil {
		return fmt.Errorf("attribute outputs: %w", err)
	}
	if err := q.ResolveFailures(ctx, db.ResolveFailuresParams{FinishedAt: d.FinishedAt, DeploymentID: d.ID, Repo: d.Repo}); err != nil {
		return fmt.Errorf("resolve failures: %w", err)
	}
	return nil
}

// FailureInput is a change failure recorded by hand or by a source such as
// an incident tool. DeploymentID names the deployment blamed; nil blames the
// one that was live when the failure was detected. A zero DetectedAt is now.
type FailureInput struct {
	Repo          string
	DeploymentID  *int64
	DetectedAt    time.Time
	FixWorkItemID string
	Source        string
	ExternalID    string
	Note          string
}

// FailureResult is the failure RecordChangeFailure left behind; Created is
// false when one with the same source and external ID existed.
type FailureResult struct {
	Failure db.ChangeFailure
	Created bool
}

// RecordChangeFailure records a change failure. When a successful
// deployment that recovers it is already recorded, it is resolved at once.
func (s *Service) RecordChangeFailure(ctx context.Context, in FailureInput) (FailureResult, error) {
	switch {
	case in.Repo == "":
		return FailureResult{}, fmt.Errorf("%w: a change failure's repo is required", ErrInvalid)
	case in.Source == "" || in.ExternalID == "":
		return FailureResult{}, fmt.Errorf("%w: a change failure's source and external_id are required; they make recording it again a no-op", ErrInvalid)
	}
	if in.DetectedAt.IsZero() {
		in.DetectedAt = time.Now()
	}
	var res FailureResult
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := q.LockRepoDelivery(ctx, in.Repo); err != nil {
			return fmt.Errorf("lock %s's deliveries: %w", in.Repo, err)
		}
		deployment := in.DeploymentID
		if deployment != nil {
			d, err := q.GetDeployment(ctx, *deployment)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && d.Repo != in.Repo) {
				return fmt.Errorf("%w: %s has no deployment %d", ErrInvalid, in.Repo, *deployment)
			}
			if err != nil {
				return fmt.Errorf("read deployment %d: %w", *deployment, err)
			}
		} else {
			live, err := q.LatestDeploymentBefore(ctx, db.LatestDeploymentBeforeParams{Repo: in.Repo, At: in.DetectedAt})
			switch {
			case err == nil:
				deployment = &live.ID
			case !errors.Is(err, pgx.ErrNoRows):
				return fmt.Errorf("find the live deployment: %w", err)
			}
		}
		if in.FixWorkItemID != "" {
			if _, err := q.GetItem(ctx, in.FixWorkItemID); err != nil {
				return fmt.Errorf("%w: fix_work_item_id: %w", ErrInvalid, notFound(err, "work item "+in.FixWorkItemID))
			}
		}
		f, created, err := recordFailure(ctx, q, db.InsertChangeFailureParams{
			Repo: in.Repo, DeploymentID: deployment, DetectedAt: in.DetectedAt, FixWorkItemID: nilIfEmpty(in.FixWorkItemID),
			Source: in.Source, ExternalID: in.ExternalID, Note: in.Note,
		})
		res = FailureResult{Failure: f, Created: created}
		return err
	})
	return res, err
}

// recordFailure inserts a failure, or reads the one with the same source and
// external ID, and resolves a new one against the deployments already
// recorded. The caller holds the repository's delivery lock.
func recordFailure(ctx context.Context, q *db.Queries, p db.InsertChangeFailureParams) (db.ChangeFailure, bool, error) {
	f, err := q.InsertChangeFailure(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		f, err = q.GetChangeFailureBySource(ctx, db.GetChangeFailureBySourceParams{Source: p.Source, ExternalID: p.ExternalID})
		if err == nil && f.Repo != p.Repo {
			err = fmt.Errorf("%w: change failure %s/%s is recorded for %s, not %s", ErrInvalid, p.Source, p.ExternalID, f.Repo, p.Repo)
		}
		return f, false, err
	}
	if err != nil {
		return db.ChangeFailure{}, false, fmt.Errorf("record change failure: %w", err)
	}
	resolved, err := q.ResolveFailure(ctx, f.ID)
	switch {
	case err == nil:
		return resolved, true, nil
	case errors.Is(err, pgx.ErrNoRows):
		return f, true, nil
	}
	return db.ChangeFailure{}, false, fmt.Errorf("resolve change failure: %w", err)
}

// recordFix records the change failure a new fix item names: its output's
// production deployment is blamed, detected when the item was created. An
// output no production deployment shipped failed nowhere in production, so
// nothing is recorded; the item still counts as rework. The caller holds the
// item's row.
func recordFix(ctx context.Context, q *db.Queries, item db.WorkItem) error {
	if item.FixesOutputID == nil {
		return nil
	}
	o, err := q.GetOutput(ctx, *item.FixesOutputID)
	if err != nil {
		return fmt.Errorf("%w: fixes_output_id: %w", ErrInvalid, notFound(err, "output "+strconv.FormatInt(*item.FixesOutputID, 10)))
	}
	if err := q.LockRepoDelivery(ctx, o.Repo); err != nil {
		return fmt.Errorf("lock %s's deliveries: %w", o.Repo, err)
	}
	d, err := q.OutputDeployment(ctx, o.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the deployment of output %d: %w", o.ID, err)
	}
	_, _, err = recordFailure(ctx, q, db.InsertChangeFailureParams{
		Repo: o.Repo, DeploymentID: &d.ID, DetectedAt: item.CreatedAt, FixWorkItemID: &item.ID,
		Source: FactorySource, ExternalID: "fix:" + item.ID, Note: "fix item: " + item.Title,
	})
	return err
}

// Metrics computes the delivery metrics of repo over [from, to), grouped by
// groupBy (see dora.Compute), from the database alone: the same window gives
// the same figures whenever it is asked.
func (s *Service) Metrics(ctx context.Context, repo string, from, to time.Time, groupBy string) (dora.Report, error) {
	if repo == "" {
		return dora.Report{}, fmt.Errorf("%w: repo is required", ErrInvalid)
	}
	in := dora.Input{Repo: repo, From: from, To: to, GroupBy: groupBy}
	// One snapshot, so the four reads agree.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := db.New(tx)
		items, err := q.DoraItems(ctx, repo)
		if err != nil {
			return fmt.Errorf("read items: %w", err)
		}
		events, err := q.DoraItemEvents(ctx, repo)
		if err != nil {
			return fmt.Errorf("read item events: %w", err)
		}
		outputs, err := q.DoraOutputs(ctx, repo)
		if err != nil {
			return fmt.Errorf("read outputs: %w", err)
		}
		deployments, err := q.DoraDeployments(ctx, repo)
		if err != nil {
			return fmt.Errorf("read deployments: %w", err)
		}
		failures, err := q.DoraFailures(ctx, repo)
		if err != nil {
			return fmt.Errorf("read change failures: %w", err)
		}
		in.Items = doraItems(items, events)
		for _, o := range outputs {
			in.Outputs = append(in.Outputs, dora.Output{
				ID: o.ID, ItemID: o.WorkItemID, FirstCommitAt: o.FirstCommitAt, OpenedAt: o.CreatedAt, MergedAt: o.MergedAt,
				DeploymentID: o.DeploymentID, DeployedAt: o.DeployedAt,
			})
		}
		for _, d := range deployments {
			in.Deployments = append(in.Deployments, dora.Deployment{ID: d.ID, Success: d.Status == DeploySuccess, FinishedAt: d.FinishedAt})
		}
		for _, f := range failures {
			in.Failures = append(in.Failures, dora.Failure{ID: f.ID, DeploymentID: f.DeploymentID, DetectedAt: f.DetectedAt, ResolvedAt: f.ResolvedAt})
		}
		in.DeploymentSignal = len(deployments) > 0
		return nil
	})
	if err != nil {
		return dora.Report{}, err
	}
	r, err := dora.Compute(in)
	if errors.Is(err, dora.ErrInvalid) {
		return dora.Report{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return r, err
}

// doraItems joins items with their first ready and first claim. The worker
// kind is the claiming worker's for a claimed event, and cluster for an item
// the launcher planned (moved to in_progress by a transition event).
func doraItems(items []db.DoraItemsRow, events []db.DoraItemEventsRow) []dora.Item {
	out := make([]dora.Item, 0, len(items))
	index := make(map[string]int, len(items))
	for _, i := range items {
		index[i.ID] = len(out)
		out = append(out, dora.Item{ID: i.ID, Source: i.Source, Fix: i.Fix, CreatedAt: i.CreatedAt})
	}
	for _, e := range events {
		item := &out[index[e.WorkItemID]]
		switch {
		case deref(e.ToState) == Ready && item.ReadyAt == nil:
			item.ReadyAt = &e.At
		case deref(e.ToState) == InProgress && item.ClaimedAt == nil:
			item.ClaimedAt = &e.At
			item.ClaimantKind = WorkerCluster
			if e.Type == EventClaimed && e.WorkerKind != nil {
				item.ClaimantKind = *e.WorkerKind
			}
		}
	}
	return out
}

// RevertInput is a merged revert of a pull request the factory recorded:
// RevertedURL in Repo, reverted by RevertURL, merged at At.
type RevertInput struct {
	Repo        string
	RevertedURL string
	RevertURL   string
	At          time.Time
	Source      string
}

// RecordRevert records the change failure a merged revert reveals: it
// blames the deployment that shipped the reverted output and, with no fix
// item, is resolved by the next successful production deployment, which
// ships the revert. A revert of a pull request the factory did not record,
// or of one no production deployment shipped, records nothing and says why.
func (s *Service) RecordRevert(ctx context.Context, in RevertInput) (res FailureResult, reason string, err error) {
	if in.Repo == "" || in.RevertedURL == "" || in.RevertURL == "" || in.Source == "" || in.At.IsZero() {
		return FailureResult{}, "", fmt.Errorf("%w: a revert needs its repo, both pull requests, its source and when it merged", ErrInvalid)
	}
	err = s.inTx(ctx, func(q *db.Queries) error {
		o, err := q.GetPullOutput(ctx, db.GetPullOutputParams{Repo: in.Repo, Url: in.RevertedURL})
		if errors.Is(err, pgx.ErrNoRows) {
			reason = "pull request " + in.RevertedURL + " is not a factory output"
			return nil
		}
		if err != nil {
			return fmt.Errorf("read output %s: %w", in.RevertedURL, err)
		}
		if err := q.LockRepoDelivery(ctx, o.Repo); err != nil {
			return fmt.Errorf("lock %s's deliveries: %w", o.Repo, err)
		}
		d, err := q.OutputDeployment(ctx, o.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			reason = "pull request " + in.RevertedURL + " was reverted before a production deployment shipped it"
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the deployment of output %d: %w", o.ID, err)
		}
		f, created, err := recordFailure(ctx, q, db.InsertChangeFailureParams{
			Repo: o.Repo, DeploymentID: &d.ID, DetectedAt: in.At, Source: in.Source,
			ExternalID: "revert:" + in.RevertURL, Note: "reverted by " + in.RevertURL,
		})
		res = FailureResult{Failure: f, Created: created}
		if err == nil && !created {
			reason = "revert already recorded"
		}
		return err
	})
	return res, reason, err
}
