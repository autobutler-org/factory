package work_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/lease"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/work"
)

func TestPreviewReportInputValidation(t *testing.T) {
	tests := []struct {
		name    string
		in      work.PreviewReportInput
		wantErr string
	}{
		{
			name:    "port below 1024",
			in:      work.PreviewReportInput{Port: 80, State: work.PreviewStarting},
			wantErr: "port",
		},
		{
			name:    "port above 65535",
			in:      work.PreviewReportInput{Port: 70000, State: work.PreviewReady},
			wantErr: "port",
		},
		{
			name:    "zero port",
			in:      work.PreviewReportInput{Port: 0, State: work.PreviewReady},
			wantErr: "port",
		},
		{
			name:    "invalid state",
			in:      work.PreviewReportInput{Port: 3000, State: work.PreviewStopped},
			wantErr: "state",
		},
		{
			name:    "empty state",
			in:      work.PreviewReportInput{Port: 3000, State: ""},
			wantErr: "state",
		},
		{
			name:    "negative ttl",
			in:      work.PreviewReportInput{Port: 3000, State: work.PreviewReady, TTL: -time.Minute},
			wantErr: "ttl",
		},
	}
	svc := work.New(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.ReportPreview(context.Background(), "step-1", "worker-1", tt.in, "preview.example.com")
			if !errors.Is(err, work.ErrInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ReportPreview = %v, want ErrInvalid mentioning %q", err, tt.wantErr)
			}
		})
	}
}

func TestPreviewJSONOmitsPodIP(t *testing.T) {
	p := work.Preview{
		ID:         "p1",
		WorkItemID: "i1",
		StepID:     "s1",
		Repo:       "o/web",
		Branch:     "factory/feat",
		CommitSHA:  "abc1234",
		PodName:    "worker-abc-xyz",
		Port:       3000,
		URL:        "https://worker-abc-xyz.preview.example.com",
		State:      work.PreviewReady,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pod_ip") {
		t.Errorf("Preview JSON leaked pod_ip: %s", raw)
	}
	for _, want := range []string{`"pod_name":"worker-abc-xyz"`, `"port":3000`, `"url":"https://worker-abc-xyz.preview.example.com"`, `"state":"ready"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("Preview JSON %s missing %s", raw, want)
		}
	}
}

func newPreviewService(t *testing.T, repos map[string]string) *work.Service {
	t.Helper()
	pool := dbtest.NewDB(t)
	fakes := make(map[string]*codehost.Fake, len(repos))
	for repo, cfg := range repos {
		fakes[repo] = withConfig(cfg)
	}
	return work.New(pool).WithConfigs(hosts(fakes))
}

func advanceToPreview(t *testing.T, svc *work.Service, itemID, repo string) (work.StepClaim, string) {
	t.Helper()
	ctx := context.Background()
	w, err := svc.RegisterWorker(ctx, work.WorkerInput{
		Name:         "chain-worker",
		Kind:         work.WorkerCluster,
		Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartReady(ctx, []string{"claude-code"}, 10); err != nil {
		t.Fatal(err)
	}
	// Run workspace -> implement -> gate-1 -> secret_scan -> open_pr on the repo's main sandbox.
	mainKey := itemID + "/" + repo
	for range 10 {
		cl, ok := claimStep(t, svc, w.ID, mainKey)
		if !ok {
			break
		}
		res := fakeResult(cl)
		if cl.Step.Kind == plan.Gate {
			res = succeed(`{"verdict":"pass"}`)
		}
		report(t, svc, cl, w.ID, res)
		if cl.Step.Kind == plan.OpenPR {
			break
		}
	}
	// Register a pod worker for the preview sandbox.
	reg, err := svc.RegisterPod(ctx, work.WorkerInput{
		Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}},
	}, work.Pod{
		Sandbox: "worker-prev1",
		Key:     itemID + "/" + repo + "/preview",
		Name:    "worker-prev1-pod",
		UID:     "uid-prev-1",
		IP:      "10.244.1.99",
	})
	if err != nil {
		t.Fatal(err)
	}
	cl, ok := claimStep(t, svc, reg.Worker.ID, itemID+"/"+repo+"/preview")
	if !ok || cl.Step.Kind != plan.Preview {
		t.Fatalf("claimed preview step = %+v (ok=%v), want preview step", cl.Step, ok)
	}
	return cl, reg.Worker.ID
}

func TestPreviewLifecycleReportStartStop(t *testing.T) {
	ctx := context.Background()
	svc := newPreviewService(t, map[string]string{
		"o/web": "gate = \"make check\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\nready_path = \"/healthz\"\nttl = \"4h\"\n",
	})
	res, err := svc.Upsert(ctx, work.NewItem{Title: "Add preview", Repos: []string{"o/web"}}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID

	// Initially empty slice, never nil.
	list, err := svc.Previews(ctx, itemID)
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("Previews initially = %#v, %v; want empty non-nil slice", list, err)
	}

	cl, workerID := advanceToPreview(t, svc, itemID, "o/web")

	// Report starting.
	started, err := svc.ReportPreview(ctx, cl.Step.ID, workerID, work.PreviewReportInput{
		Port:      3000,
		Branch:    "feat/preview",
		CommitSHA: "deadbeef",
		State:     work.PreviewStarting,
	}, "preview.factory.test")
	if err != nil {
		t.Fatalf("ReportPreview starting: %v", err)
	}
	if started.State != work.PreviewStarting || started.PodName != "worker-prev1-pod" || started.URL != "https://worker-prev1-pod.preview.factory.test" {
		t.Fatalf("started preview = %+v", started)
	}

	// Report ready.
	ready, err := svc.ReportPreview(ctx, cl.Step.ID, workerID, work.PreviewReportInput{
		Port:      3000,
		Branch:    "feat/preview",
		CommitSHA: "deadbeef",
		State:     work.PreviewReady,
	}, "preview.factory.test")
	if err != nil {
		t.Fatalf("ReportPreview ready: %v", err)
	}
	if ready.State != work.PreviewReady || ready.ReadyAt == nil {
		t.Fatalf("ready preview = %+v", ready)
	}

	// Ready preview must not be reaped as stuck.
	shortPolicy := lease.DefaultPolicy()
	shortPolicy.StuckAfter = time.Millisecond
	svcShort := svc.WithPolicy(shortPolicy)
	time.Sleep(5 * time.Millisecond)
	reap, err := svcShort.Reap(ctx)
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if reap.StepsStuck != 0 {
		t.Errorf("ready preview was reaped as stuck: %+v", reap)
	}

	// StopPreview stops the preview and cancels the running preview step.
	stopped, err := svc.StopPreview(ctx, itemID, "o/web", "user_stopped", work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatalf("StopPreview: %v", err)
	}
	if len(stopped) != 1 || stopped[0].State != work.PreviewStopped || stopped[0].StopReason != "user_stopped" {
		t.Fatalf("stopped = %+v", stopped)
	}
	if st := step(t, svc, itemID, "o/web/preview").State; st != plan.Canceled {
		t.Errorf("preview step state after stop = %s, want canceled", st)
	}

	// StartPreview resets the preview step to ready.
	reset, err := svc.StartPreview(ctx, itemID, "", work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatalf("StartPreview: %v", err)
	}
	if reset.State != plan.Ready || reset.Attempts != 0 {
		t.Errorf("reset step = %+v, want ready with 0 attempts", reset)
	}
}

func TestPreviewFailureDoesNotFailItem(t *testing.T) {
	ctx := context.Background()
	svc := newPreviewService(t, map[string]string{
		"o/web": "gate = \"make check\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\n",
	})
	res, err := svc.Upsert(ctx, work.NewItem{Title: "Add preview", Repos: []string{"o/web"}}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID
	cl, workerID := advanceToPreview(t, svc, itemID, "o/web")

	if _, err := svc.ReportPreview(ctx, cl.Step.ID, workerID, work.PreviewReportInput{
		Port:  3000,
		State: work.PreviewStarting,
	}, "preview.factory.test"); err != nil {
		t.Fatal(err)
	}

	// Non-retryable failure fails ONLY the preview step and preview row; item stays in_review and review-1 stays ready.
	st, err := svc.ReportStepResult(ctx, cl.Step.ID, workerID, work.StepResult{
		Outcome:   work.StepFailed,
		Reason:    "preview command crashed",
		Retryable: false,
	})
	if err != nil {
		t.Fatalf("ReportStepResult: %v", err)
	}
	if st.State != plan.Failed {
		t.Errorf("preview step state = %s, want failed", st.State)
	}
	if got := itemState(t, svc, itemID); got != work.InReview {
		t.Errorf("item state = %s, want in_review", got)
	}
	if got := step(t, svc, itemID, "o/web/review-1").State; got != plan.Ready {
		t.Errorf("review-1 state = %s, want ready", got)
	}
	previews, err := svc.Previews(ctx, itemID)
	if err != nil || len(previews) != 1 || previews[0].State != work.PreviewFailed {
		t.Errorf("previews = %+v, %v; want 1 failed preview", previews, err)
	}
}

func TestPreviewStopsOnPRMergeAndStateChange(t *testing.T) {
	ctx := context.Background()
	svc := newPreviewService(t, map[string]string{
		"o/web": "gate = \"make check\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\n",
	})
	res, err := svc.Upsert(ctx, work.NewItem{Title: "Add preview", Repos: []string{"o/web"}}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID
	cl, workerID := advanceToPreview(t, svc, itemID, "o/web")
	if _, err := svc.ReportPreview(ctx, cl.Step.ID, workerID, work.PreviewReportInput{
		Port:  3000,
		State: work.PreviewReady,
	}, "preview.factory.test"); err != nil {
		t.Fatal(err)
	}

	// Observing PR merged stops the preview with pr_merged.
	if _, err := svc.ObservePull(ctx, itemID, work.OutputInput{
		Repo:   "o/web",
		Kind:   work.KindPullRequest,
		URL:    "https://codehost.test/o/web/pull/1",
		Status: work.OutputMerged,
	}, work.Actor{Kind: work.ActorSystem, ID: "poller"}); err != nil {
		t.Fatalf("ObservePull: %v", err)
	}
	previews, err := svc.Previews(ctx, itemID)
	if err != nil || len(previews) != 1 || previews[0].State != work.PreviewStopped || previews[0].StopReason != "pr_merged" {
		t.Errorf("previews after merge = %+v, %v; want stopped with pr_merged", previews, err)
	}
}

func TestPreviewStopsOnStateTransition(t *testing.T) {
	ctx := context.Background()
	svc := newPreviewService(t, map[string]string{
		"o/web": "gate = \"make check\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\n",
	})
	res, err := svc.Upsert(ctx, work.NewItem{Title: "Add preview", Repos: []string{"o/web"}}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID
	cl, workerID := advanceToPreview(t, svc, itemID, "o/web")
	if _, err := svc.ReportPreview(ctx, cl.Step.ID, workerID, work.PreviewReportInput{
		Port:  3000,
		State: work.PreviewReady,
	}, "preview.factory.test"); err != nil {
		t.Fatal(err)
	}

	// Moving out of in_review stops active previews with state_changed.
	if _, err := svc.Transition(ctx, itemID, work.Blocked, "waiting on design", work.Actor{Kind: work.ActorUser, ID: "alice"}); err != nil {
		t.Fatalf("Transition: %v", err)
	}
	previews, err := svc.Previews(ctx, itemID)
	if err != nil || len(previews) != 1 || previews[0].State != work.PreviewStopped || previews[0].StopReason != "state_changed" {
		t.Errorf("previews after transition = %+v, %v; want stopped with state_changed", previews, err)
	}
}
