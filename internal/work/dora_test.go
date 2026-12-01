package work_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/dora"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
)

const doraRepo = "o/app"

// mergedPull records a merged pull request on a new item and returns both.
func mergedPull(t *testing.T, svc *work.Service, title string) (db.WorkItem, db.WorkOutput) {
	t.Helper()
	item := mustCreate(t, svc, work.NewItem{Title: title, Repos: []string{doraRepo}})
	out, err := svc.RecordOutput(context.Background(), item.ID, work.OutputInput{
		Repo: doraRepo, Kind: work.KindPullRequest, URL: "https://codehost.test/" + doraRepo + "/pull/" + title, Status: work.OutputMerged,
	}, user)
	if err != nil {
		t.Fatal(err)
	}
	if out.MergedAt == nil {
		t.Fatal("a merged output has no merged_at")
	}
	return item, out
}

func deploy(t *testing.T, svc *work.Service, id, status string, finished time.Time) db.Deployment {
	t.Helper()
	res, err := svc.RecordDeployment(context.Background(), work.DeploymentInput{
		Repo: doraRepo, Environment: "production", Status: status, FinishedAt: finished, Source: "ci", ExternalID: id,
	})
	if err != nil || !res.Changed {
		t.Fatalf("RecordDeployment %s = %+v, %v", id, res, err)
	}
	return res.Deployment
}

// shippedBy returns the deployment an output is attributed to, or 0.
func shippedBy(t *testing.T, pool *pgxpool.Pool, output int64) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(), `SELECT coalesce((SELECT deployment_id FROM output_deployments WHERE output_id = $1), 0)`, output).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func failures(t *testing.T, pool *pgxpool.Pool) []db.ChangeFailure {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT id, deployment_id, resolved_by_deployment_id, fix_work_item_id, source, external_id FROM change_failures ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []db.ChangeFailure
	for rows.Next() {
		var f db.ChangeFailure
		if err := rows.Scan(&f.ID, &f.DeploymentID, &f.ResolvedByDeploymentID, &f.FixWorkItemID, &f.Source, &f.ExternalID); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func TestRecordDeploymentAttributesOutputs(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	now := time.Now()
	_, a := mergedPull(t, svc, "1")
	_, b := mergedPull(t, svc, "2")

	later := deploy(t, svc, "later", work.DeploySuccess, now.Add(2*time.Hour))
	if shippedBy(t, pool, a.ID) != later.ID || shippedBy(t, pool, b.ID) != later.ID {
		t.Fatal("one deployment should ship both merged outputs")
	}
	// Recorded late, an earlier deployment takes the outputs it shipped first.
	earlier := deploy(t, svc, "earlier", work.DeploySuccess, now.Add(time.Hour))
	if shippedBy(t, pool, a.ID) != earlier.ID {
		t.Errorf("output a = deployment %d, want the earlier %d", shippedBy(t, pool, a.ID), earlier.ID)
	}

	// An output seen merged after a deployment that finished later is
	// given to it at once.
	_, c := mergedPull(t, svc, "3")
	if shippedBy(t, pool, c.ID) != earlier.ID {
		t.Errorf("output c = deployment %d, want %d, recorded before it merged", shippedBy(t, pool, c.ID), earlier.ID)
	}
	// One that merged after every deployment waits for the next one.
	d := mustCreate(t, svc, work.NewItem{Title: "4", Repos: []string{doraRepo}})
	waiting, err := svc.RecordOutput(ctx, d.ID, work.OutputInput{
		Repo: doraRepo, Kind: work.KindPullRequest, URL: "https://codehost.test/o/app/pull/4", Status: work.OutputMerged, MergedAt: ptr(now.Add(5 * time.Hour)),
	}, user)
	if err != nil || shippedBy(t, pool, waiting.ID) != 0 {
		t.Errorf("an output merged after the last deployment = deployment %d, %v; want none", shippedBy(t, pool, waiting.ID), err)
	}

	res, err := svc.RecordDeployment(ctx, work.DeploymentInput{
		Repo: doraRepo, Environment: "production", Status: work.DeploySuccess, FinishedAt: now.Add(2 * time.Hour), Source: "ci", ExternalID: "later",
	})
	if err != nil || res.Changed || res.Reason == "" {
		t.Errorf("the same deployment again = %+v, %v; want no change and a reason", res, err)
	}
	res, err = svc.RecordDeployment(ctx, work.DeploymentInput{
		Repo: doraRepo, Environment: "staging", Status: work.DeploySuccess, FinishedAt: now.Add(3 * time.Hour), Source: "ci", ExternalID: "staging",
	})
	if err != nil || res.Changed || res.Deployment.ID != 0 {
		t.Errorf("a staging deployment = %+v, %v; want it not stored", res, err)
	}
	if shippedBy(t, pool, waiting.ID) != 0 {
		t.Error("a staging deployment shipped an output")
	}
}

func TestRecordDeploymentValidates(t *testing.T) {
	svc, _ := newService(t)
	ok := work.DeploymentInput{Repo: doraRepo, Environment: "production", Status: work.DeploySuccess, FinishedAt: time.Now(), Source: "ci", ExternalID: "1"}
	for name, mutate := range map[string]func(*work.DeploymentInput){
		"no repo":         func(in *work.DeploymentInput) { in.Repo = "" },
		"no environment":  func(in *work.DeploymentInput) { in.Environment = "" },
		"unknown status":  func(in *work.DeploymentInput) { in.Status = "pending" },
		"no finish":       func(in *work.DeploymentInput) { in.FinishedAt = time.Time{} },
		"start after end": func(in *work.DeploymentInput) { in.StartedAt = ptr(in.FinishedAt.Add(time.Second)) },
		"no external id":  func(in *work.DeploymentInput) { in.ExternalID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			in := ok
			mutate(&in)
			if _, err := svc.RecordDeployment(context.Background(), in); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestProductionEnvironmentsComeFromTheRepositoryConfig(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	svc := work.New(pool).WithConfigs(hosts(map[string]*codehost.Fake{
		doraRepo:   withConfig("gate = \"make check\"\n[delivery]\nproduction_environments = [\"prod-eu\"]\n"),
		"o/noconf": {},
		"o/bad":    withConfig("gate = \"\""),
	}))
	for _, tc := range []struct {
		repo string
		want []string
		err  error
	}{
		{doraRepo, []string{"prod-eu"}, nil},
		{"o/noconf", []string{"production"}, nil},
		{"o/bad", nil, work.ErrInvalid},
		{"o/unreachable", nil, work.ErrConfigUnavailable},
	} {
		got, err := svc.ProductionEnvironments(ctx, tc.repo)
		if !slices.Equal(got, tc.want) || !errors.Is(err, tc.err) {
			t.Errorf("ProductionEnvironments(%s) = %v, %v; want %v, %v", tc.repo, got, err, tc.want, tc.err)
		}
	}
	res, err := svc.RecordDeployment(ctx, work.DeploymentInput{
		Repo: doraRepo, Environment: "production", Status: work.DeploySuccess, FinishedAt: time.Now(), Source: "ci", ExternalID: "1",
	})
	if err != nil || res.Changed {
		t.Errorf("a deployment to production where prod-eu is production = %+v, %v; want it not stored", res, err)
	}
}

func TestFailedDeploymentIsResolvedByTheNextSuccess(t *testing.T) {
	svc, pool := newService(t)
	now := time.Now()
	failed := deploy(t, svc, "1", work.DeployFailure, now)
	fs := failures(t, pool)
	if len(fs) != 1 || fs[0].DeploymentID == nil || *fs[0].DeploymentID != failed.ID || fs[0].ResolvedByDeploymentID != nil {
		t.Fatalf("failures = %+v, want one open failure blaming deployment %d", fs, failed.ID)
	}
	next := deploy(t, svc, "2", work.DeploySuccess, now.Add(time.Minute))
	fs = failures(t, pool)
	if fs[0].ResolvedByDeploymentID == nil || *fs[0].ResolvedByDeploymentID != next.ID {
		t.Errorf("failure resolved by %v, want %d", fs[0].ResolvedByDeploymentID, next.ID)
	}
}

func TestFixItemRecordsAFailureThatItsDeploymentResolves(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	_, broken := mergedPull(t, svc, "broken")
	now := time.Now()
	shipped := deploy(t, svc, "1", work.DeploySuccess, now)

	fix := mustCreate(t, svc, work.NewItem{Title: "fix it", Repos: []string{doraRepo}, Kind: work.KindFix, FixesOutputID: &broken.ID})
	if fix.Kind != work.KindFix || fix.FixesOutputID == nil || *fix.FixesOutputID != broken.ID {
		t.Fatalf("fix item = kind %s, fixes %v", fix.Kind, fix.FixesOutputID)
	}
	fs := failures(t, pool)
	if len(fs) != 1 || *fs[0].DeploymentID != shipped.ID || fs[0].FixWorkItemID == nil || *fs[0].FixWorkItemID != fix.ID || fs[0].Source != work.FactorySource {
		t.Fatalf("failures = %+v, want one blaming %d with the fix item", fs, shipped.ID)
	}

	// A deployment without the fix does not resolve it.
	deploy(t, svc, "2", work.DeploySuccess, now.Add(time.Minute))
	if fs := failures(t, pool); fs[0].ResolvedByDeploymentID != nil {
		t.Fatal("a deployment that did not ship the fix resolved the failure")
	}
	if _, err := svc.RecordOutput(ctx, fix.ID, work.OutputInput{
		Repo: doraRepo, Kind: work.KindPullRequest, URL: "https://codehost.test/o/app/pull/fix", Status: work.OutputMerged, MergedAt: ptr(now.Add(30 * time.Minute)),
	}, user); err != nil {
		t.Fatal(err)
	}
	withFix := deploy(t, svc, "3", work.DeploySuccess, now.Add(time.Hour))
	if fs := failures(t, pool); fs[0].ResolvedByDeploymentID == nil || *fs[0].ResolvedByDeploymentID != withFix.ID {
		t.Errorf("failure resolved by %v, want the deployment that shipped the fix, %d", fs[0].ResolvedByDeploymentID, withFix.ID)
	}

	// A fix for an output never deployed is rework, not a production failure.
	later := mustCreate(t, svc, work.NewItem{Title: "later", Repos: []string{doraRepo}})
	undeployed, err := svc.RecordOutput(ctx, later.ID, work.OutputInput{
		Repo: doraRepo, Kind: work.KindPullRequest, URL: "https://codehost.test/o/app/pull/later", Status: work.OutputMerged, MergedAt: ptr(now.Add(3 * time.Hour)),
	}, user)
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, svc, work.NewItem{Title: "fix the undeployed", Repos: []string{doraRepo}, Kind: work.KindFix, FixesOutputID: &undeployed.ID})
	if n := len(failures(t, pool)); n != 1 {
		t.Errorf("%d failures after fixing an undeployed output, want still 1", n)
	}
}

func TestUpsertValidatesKind(t *testing.T) {
	svc, _ := newService(t)
	for name, in := range map[string]work.NewItem{
		"unknown kind":            {Title: "t", Kind: "bug"},
		"fixes without fix kind":  {Title: "t", FixesOutputID: ptr(int64(1))},
		"fixes an unknown output": {Title: "t", Kind: work.KindFix, FixesOutputID: ptr(int64(999))},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := svc.Upsert(context.Background(), in, user); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestRecordChangeFailure(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	now := time.Now()
	live := deploy(t, svc, "1", work.DeploySuccess, now.Add(-time.Hour))
	next := deploy(t, svc, "2", work.DeploySuccess, now.Add(time.Hour))

	// Blames what was live when it was detected and, recorded after the
	// deployment that recovers it, is resolved at once.
	in := work.FailureInput{Repo: doraRepo, DetectedAt: now, Source: "pager", ExternalID: "INC-1", Note: "checkout is down"}
	res, err := svc.RecordChangeFailure(ctx, in)
	if err != nil || !res.Created {
		t.Fatalf("RecordChangeFailure = %+v, %v", res, err)
	}
	f := res.Failure
	if *f.DeploymentID != live.ID || f.ResolvedByDeploymentID == nil || *f.ResolvedByDeploymentID != next.ID {
		t.Errorf("failure = blamed %v, resolved by %v; want %d and %d", f.DeploymentID, f.ResolvedByDeploymentID, live.ID, next.ID)
	}
	again, err := svc.RecordChangeFailure(ctx, in)
	if err != nil || again.Created || again.Failure.ID != f.ID {
		t.Errorf("the same failure again = %+v, %v; want the first one", again, err)
	}
	if n := len(failures(t, pool)); n != 1 {
		t.Errorf("%d failures, want 1", n)
	}

	for name, bad := range map[string]work.FailureInput{
		"no repo":               {Source: "pager", ExternalID: "x"},
		"no external id":        {Repo: doraRepo, Source: "pager"},
		"unknown deployment":    {Repo: doraRepo, Source: "pager", ExternalID: "x", DeploymentID: ptr(int64(999))},
		"another repo's deploy": {Repo: "o/other", Source: "pager", ExternalID: "x", DeploymentID: &live.ID},
		"unknown fix item":      {Repo: doraRepo, Source: "pager", ExternalID: "x", FixWorkItemID: "00000000-0000-0000-0000-000000000000"},
		"same id, another repo": {Repo: "o/other", Source: "pager", ExternalID: "INC-1"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := svc.RecordChangeFailure(ctx, bad); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestMetrics(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	from := time.Now().Add(-time.Hour)

	t.Run("without a deployment signal, lead time stops at the merge", func(t *testing.T) {
		item, _ := mergedPull(t, svc, "1")
		r, err := svc.Metrics(ctx, doraRepo, from, time.Now().Add(time.Hour), "")
		if err != nil {
			t.Fatal(err)
		}
		if r.Total.LeadTimeEnd != dora.EndMerged || r.Total.LeadTime == nil || r.Total.DeploymentFrequency != nil || len(r.Missing) != 1 {
			t.Errorf("report = %+v, want partial lead time and a note", r.Total)
		}
		if !slices.Equal(r.Total.Items, []string{item.ID}) {
			t.Errorf("items = %v, want %s", r.Total.Items, item.ID)
		}
	})

	t.Run("with deployments, every metric", func(t *testing.T) {
		w, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "laptop", Kind: work.WorkerLocal})
		if err != nil {
			t.Fatal(err)
		}
		item := mustCreate(t, svc, work.NewItem{Title: "local", Repos: []string{doraRepo}})
		if _, err := svc.Claim(ctx, item.ID, w.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RecordWorkerOutput(ctx, item.ID, w.ID, work.OutputInput{
			Repo: doraRepo, Kind: work.KindCommit, SHA: "abc", FirstCommitAt: ptr(from),
		}); err != nil {
			t.Fatal(err)
		}
		deploy(t, svc, "1", work.DeployFailure, time.Now())
		deploy(t, svc, "2", work.DeploySuccess, time.Now().Add(time.Minute))
		r, err := svc.Metrics(ctx, doraRepo, from, time.Now().Add(time.Hour), dora.ByClaimantKind)
		if err != nil {
			t.Fatal(err)
		}
		m := r.Total
		if m.LeadTimeEnd != dora.EndDeployed || m.Deployments != 1 || m.LeadTime == nil || m.LeadTime.Count != 2 ||
			m.ChangeFailureRate == nil || *m.ChangeFailureRate != 0.5 || m.RecoveryTime == nil || len(r.Missing) != 0 {
			t.Errorf("total = %+v, want two outputs shipped by one deployment and one recovered failure", m)
		}
		if m.LeadTime.P90 < time.Hour.Seconds() {
			t.Errorf("lead time p90 = %vs, want at least the hour since the given first commit", m.LeadTime.P90)
		}
		var kinds []string
		for _, g := range r.Groups {
			kinds = append(kinds, g.Group)
		}
		if !slices.Equal(kinds, []string{work.WorkerLocal, dora.None}) {
			t.Errorf("groups = %v, want local and none", kinds)
		}
		if q := r.Groups[0].Segments[dora.SegmentQueue]; q == nil || q.Count != 1 {
			t.Errorf("local queue segment = %+v, want one claim", q)
		}
	})

	t.Run("refuses a bad window", func(t *testing.T) {
		for _, tc := range []struct{ repo, groupBy string }{{"", ""}, {doraRepo, "repo"}} {
			if _, err := svc.Metrics(ctx, tc.repo, from, from.Add(time.Hour), tc.groupBy); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("Metrics(%q, %q) = %v, want ErrInvalid", tc.repo, tc.groupBy, err)
			}
		}
		if _, err := svc.Metrics(ctx, doraRepo, from, from, ""); !errors.Is(err, work.ErrInvalid) {
			t.Error(fmt.Sprint("an empty window is not ErrInvalid: ", err))
		}
	})
}
