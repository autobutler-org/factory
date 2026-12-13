package launcher_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

const previewConfigTOML = "gate = \"make check\"\nrequire_approval = true\n[automate]\nmerge = \"off\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\nready_path = \"/healthz\"\nttl = \"1h\"\n"

func previewHost(repo, sha string) *codehost.Fake {
	h := &codehost.Fake{
		Repo:  repo,
		Files: map[string]string{repoconfig.Path: previewConfigTOML},
		Pulls: []codehost.Pull{{
			Number:  1,
			State:   "open",
			HTMLURL: "https://github.test/" + repo + "/pull/1",
		}},
		HeadChecks: map[string][]codehost.Check{
			sha: {{Name: "ci", State: codehost.CheckPending}},
		},
	}
	h.Pulls[0].Head.Ref = branch
	h.Pulls[0].Head.Sha = sha
	return h
}

func (e env) wirePreviewHosts(hosts map[string]*codehost.Fake) {
	lookup := func(_ context.Context, repo string) (codehost.Host, error) {
		return hosts[repo], nil
	}
	e.l.Work = e.svc.WithConfigs(work.Configs{Host: lookup})
	e.l.Host = lookup
	e.l.PollInterval = 0
}

// advanceChainToOpenPR drives the repository's main chain through open_pr so
// the side-branch preview step becomes ready and the item has an open PR.
func (e env) advanceChainToOpenPR(t *testing.T, itemID, repo string, prNumber int) {
	t.Helper()
	ctx := context.Background()
	w, err := e.svc.RegisterWorker(ctx, work.WorkerInput{
		Name:         "chain-" + itemID[:8] + "-" + repo,
		Kind:         work.WorkerCluster,
		Capabilities: work.Capabilities{Harnesses: []string{"claude"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mainKey := itemID + "/" + repo
	for range 10 {
		cl, ok, err := e.svc.ClaimStep(ctx, w.ID, mainKey)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Fatalf("main chain %s stopped before open_pr", mainKey)
		}
		res := work.StepResult{Outcome: work.StepSucceeded, Result: json.RawMessage(`{"verdict":"pass"}`)}
		if cl.Step.Kind == plan.OpenPR {
			res.Outputs = []work.OutputInput{{
				Repo:   repo,
				Kind:   work.KindPullRequest,
				Branch: branch,
				URL:    fmt.Sprintf("https://github.test/%s/pull/%d", repo, prNumber),
				Status: work.OutputOpen,
			}}
		}
		if _, err := e.svc.ReportStepResult(ctx, cl.Step.ID, w.ID, res); err != nil {
			t.Fatal(err)
		}
		if cl.Step.Kind == plan.OpenPR {
			return
		}
	}
	t.Fatalf("main chain %s did not reach open_pr", mainKey)
}

// claimAndReportPreview simulates the preview pod registering, claiming the
// preview step, and reporting ready on sha.
func (e env) claimAndReportPreview(t *testing.T, sb sandbox.Sandbox, sha string) work.Preview {
	t.Helper()
	ctx := context.Background()
	e.rt.SetPhase(sb.Name, sandbox.PhaseRunning)
	podName := sb.Name + "-pod12"
	reg, err := e.svc.RegisterPod(ctx, work.WorkerInput{
		Capabilities: work.Capabilities{Harnesses: []string{"claude"}},
	}, work.Pod{
		Sandbox: sb.Name,
		Key:     sb.Key,
		Name:    podName,
		UID:     "uid-" + sb.Name,
		IP:      "10.244.0.50",
	})
	if err != nil {
		t.Fatal(err)
	}
	cl, ok, err := e.svc.ClaimStep(ctx, reg.Worker.ID, sb.Key)
	if err != nil || !ok || cl.Step.Kind != plan.Preview {
		t.Fatalf("ClaimStep(%s) = %+v, %v, %v; want preview", sb.Key, cl.Step, ok, err)
	}
	p, err := e.svc.ReportPreview(ctx, cl.Step.ID, reg.Worker.ID, work.PreviewReportInput{
		Port:      3000,
		Branch:    branch,
		CommitSHA: sha,
		State:     work.PreviewReady,
		TTL:       time.Hour,
	}, "preview.factory.test")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func findPreviewSandbox(sandboxes []sandbox.Sandbox, key string) (sandbox.Sandbox, bool) {
	for _, sb := range sandboxes {
		if sb.Key == key && sb.Phase.Live() {
			return sb, true
		}
	}
	return sandbox.Sandbox{}, false
}

func TestPreviewConcurrencyLimitsIndependentOfMaxSandboxes(t *testing.T) {
	e := newEnv(t, 1) // Only 1 normal sandbox allowed.
	e.l.MaxPreviews = 2
	e.l.MaxPreviewsPerRepo = 1

	hosts := map[string]*codehost.Fake{
		"o/a": previewHost("o/a", "sha-a"),
		"o/b": previewHost("o/b", "sha-b"),
	}
	pull2 := codehost.Pull{Number: 2, State: "open", HTMLURL: "https://github.test/o/a/pull/2"}
	pull2.Head.Ref = branch
	pull2.Head.Sha = "sha-a"
	hosts["o/a"].Pulls = append(hosts["o/a"].Pulls, pull2)
	e.wirePreviewHosts(hosts)

	item1 := e.create(t, "o/a")
	item2 := e.create(t, "o/a")
	item3 := e.create(t, "o/b")

	// Plan all 3 items and open their PRs so all 3 preview steps become ready.
	ctx := context.Background()
	if _, err := e.l.Work.StartReady(ctx, []string{"claude"}, 3); err != nil {
		t.Fatal(err)
	}
	e.advanceChainToOpenPR(t, item1.ID, "o/a", 1)
	e.advanceChainToOpenPR(t, item2.ID, "o/a", 2)
	e.advanceChainToOpenPR(t, item3.ID, "o/b", 1)

	r := e.pass(t)
	// Normal workers get 1 sandbox (MaxSandboxes=1), previews get 2 (1 for o/a due to MaxPreviewsPerRepo=1, 1 for o/b).
	var normalLive, previewLive []sandbox.Sandbox
	for _, sb := range e.sandboxes(t) {
		if sandbox.IsPreviewKey(sb.Key) {
			previewLive = append(previewLive, sb)
		} else {
			normalLive = append(normalLive, sb)
		}
	}
	if len(normalLive) != 1 {
		t.Errorf("normal live sandboxes = %d (%v), want 1 (MaxSandboxes)", len(normalLive), normalLive)
	}
	if len(previewLive) != 2 {
		t.Fatalf("preview live sandboxes = %d (%v), want 2 (1 for o/a, 1 for o/b; started=%v)", len(previewLive), previewLive, r.Started)
	}
	repos := map[string]int{}
	for _, sb := range previewLive {
		if !strings.HasPrefix(sb.Name, "fw-") || !strings.Contains(sb.Name, "-preview-") {
			t.Errorf("preview sandbox name = %q, want fw-...-preview-... format", sb.Name)
		}
		if strings.Contains(sb.Key, "/o/a/") {
			repos["o/a"]++
		}
		if strings.Contains(sb.Key, "/o/b/") {
			repos["o/b"]++
		}
	}
	if repos["o/a"] != 1 || repos["o/b"] != 1 {
		t.Errorf("preview counts by repo = %v, want o/a=1 and o/b=1", repos)
	}
}

func TestPreviewTTLExpirationStopsAndDestroysJob(t *testing.T) {
	now := time.Now().UTC()
	e := newEnv(t, 2)
	e.l.MaxPreviews = 2
	e.l.MaxPreviewsPerRepo = 2
	e.l.Now = func() time.Time { return now }

	host := previewHost("o/web", "sha-1")
	e.wirePreviewHosts(map[string]*codehost.Fake{"o/web": host})

	item := e.create(t, "o/web")
	e.pass(t)
	e.advanceChainToOpenPR(t, item.ID, "o/web", 1)
	e.pass(t)

	prevKey := item.ID + "/o/web/preview"
	sb, ok := findPreviewSandbox(e.sandboxes(t), prevKey)
	if !ok {
		t.Fatalf("preview sandbox for %s was not started", prevKey)
	}
	p := e.claimAndReportPreview(t, sb, "sha-1")

	// First pass syncs the ready PR comment.
	r := e.pass(t)
	if r.CommentsSynced != 1 {
		t.Fatalf("CommentsSynced = %d, want 1", r.CommentsSynced)
	}
	comments := host.Comments()[1]
	if len(comments) != 1 || !strings.Contains(comments[0], p.URL) || !strings.Contains(comments[0], "ready") {
		t.Fatalf("PR comments = %v, want 1 ready comment with %s", comments, p.URL)
	}

	// Second pass with no change makes no redundant comment update.
	if r := e.pass(t); r.CommentsSynced != 0 || r.PreviewsExpired != 0 {
		t.Errorf("idle pass = %+v, want no expiration and no comment sync", r)
	}

	// Advance clock past TTL (1h) -> preview expires, Job is destroyed immediately, PR comment updated in place.
	now = time.Now().UTC().Add(2 * time.Hour)
	r = e.pass(t)
	if r.PreviewsExpired != 1 {
		t.Errorf("PreviewsExpired = %d, want 1", r.PreviewsExpired)
	}
	if _, stillLive := findPreviewSandbox(e.sandboxes(t), prevKey); stillLive {
		t.Errorf("expired preview sandbox %s is still live; want immediate destruction", sb.Name)
	}
	if st := e.step(t, item.ID, "o/web/preview").State; st != plan.Canceled {
		t.Errorf("preview step state = %s, want canceled", st)
	}
	comments = host.Comments()[1]
	if len(comments) != 1 || !strings.Contains(comments[0], "stopped (ttl_expired)") {
		t.Errorf("PR comments after expiry = %v, want 1 in-place comment showing ttl_expired", comments)
	}
}

func TestPreviewCommitChangeRestartsAndUpdatesCommentInPlace(t *testing.T) {
	e := newEnv(t, 2)
	e.l.MaxPreviews = 2
	e.l.MaxPreviewsPerRepo = 2

	host := previewHost("o/web", "sha-1")
	e.wirePreviewHosts(map[string]*codehost.Fake{"o/web": host})

	item := e.create(t, "o/web")
	e.pass(t)
	e.advanceChainToOpenPR(t, item.ID, "o/web", 1)
	e.pass(t)

	prevKey := item.ID + "/o/web/preview"
	sb1, ok := findPreviewSandbox(e.sandboxes(t), prevKey)
	if !ok {
		t.Fatalf("preview sandbox 1 was not started")
	}
	e.claimAndReportPreview(t, sb1, "sha-1")
	e.pass(t)
	if comments := host.Comments()[1]; len(comments) != 1 || !strings.Contains(comments[0], "sha-1") {
		t.Fatalf("initial PR comments = %v, want 1 comment mentioning sha-1", comments)
	}

	// Push a new commit to the PR head -> poll restarts the preview, old Job is destroyed, new Job starts in the same pass.
	host.Pulls[0].Head.Sha = "sha-2"
	host.HeadChecks["sha-2"] = []codehost.Check{{Name: "ci", State: codehost.CheckPending}}
	r := e.pass(t)
	if r.Polled != 1 {
		t.Errorf("Polled = %d, want 1 (preview restart on new commit)", r.Polled)
	}
	sb2, ok := findPreviewSandbox(e.sandboxes(t), prevKey)
	if !ok || sb2.Name == sb1.Name {
		t.Fatalf("after commit push: sb2 = %+v (ok=%v), want a fresh sandbox replacing %s", sb2, ok, sb1.Name)
	}
	if _, err := e.rt.Status(context.Background(), sb1.Name); err == nil {
		t.Errorf("old preview sandbox %s still exists; want immediate destruction", sb1.Name)
	}

	// New preview pod reports ready on sha-2 -> PR comment updates in place (still 1 comment total).
	p2 := e.claimAndReportPreview(t, sb2, "sha-2")
	r = e.pass(t)
	if r.CommentsSynced != 1 {
		t.Errorf("CommentsSynced = %d, want 1", r.CommentsSynced)
	}
	comments := host.Comments()[1]
	if len(comments) != 1 || !strings.Contains(comments[0], "sha-2") || !strings.Contains(comments[0], p2.URL) {
		t.Errorf("PR comments after restart = %v, want 1 in-place comment with sha-2 and %s", comments, p2.URL)
	}
}

func TestPreviewStopAndPRMergeCloseDestroyJobAndUpdateComment(t *testing.T) {
	for _, endKind := range []string{"merged", "closed"} {
		t.Run(endKind, func(t *testing.T) {
			ctx := context.Background()
			e := newEnv(t, 2)
			e.l.MaxPreviews = 2
			e.l.MaxPreviewsPerRepo = 2

			host := previewHost("o/web", "sha-1")
			e.wirePreviewHosts(map[string]*codehost.Fake{"o/web": host})

			item := e.create(t, "o/web")
			e.pass(t)
			e.advanceChainToOpenPR(t, item.ID, "o/web", 1)
			e.pass(t)

			prevKey := item.ID + "/o/web/preview"
			sb1, ok := findPreviewSandbox(e.sandboxes(t), prevKey)
			if !ok {
				t.Fatal("preview sandbox 1 not started")
			}
			e.claimAndReportPreview(t, sb1, "sha-1")
			e.pass(t)

			// Manual stop destroys the Job immediately and updates the PR comment in place.
			if _, err := e.svc.StopPreview(ctx, item.ID, "o/web", "user_stopped", user); err != nil {
				t.Fatal(err)
			}
			e.pass(t)
			if _, live := findPreviewSandbox(e.sandboxes(t), prevKey); live {
				t.Errorf("preview sandbox %s survived manual stop", sb1.Name)
			}
			if comments := host.Comments()[1]; len(comments) != 1 || !strings.Contains(comments[0], "user_stopped") {
				t.Errorf("PR comments after manual stop = %v, want 1 comment with user_stopped", comments)
			}

			// Restart preview via StartPreview, become ready, then merge/close PR.
			if _, err := e.svc.StartPreview(ctx, item.ID, "o/web", user); err != nil {
				t.Fatal(err)
			}
			e.pass(t)
			sb2, ok := findPreviewSandbox(e.sandboxes(t), prevKey)
			if !ok {
				t.Fatal("preview sandbox 2 not started after StartPreview")
			}
			e.claimAndReportPreview(t, sb2, "sha-1")
			e.pass(t)

			if endKind == "merged" {
				host.Pulls[0].State = "closed"
				host.Pulls[0].MergedAt = time.Now().UTC().Format(time.RFC3339)
			} else {
				host.Pulls[0].State = "closed"
			}
			e.pass(t)
			if _, live := findPreviewSandbox(e.sandboxes(t), prevKey); live {
				t.Errorf("preview sandbox %s survived PR %s", sb2.Name, endKind)
			}
			wantReason := "pr_" + endKind
			if comments := host.Comments()[1]; len(comments) != 1 || !strings.Contains(comments[0], wantReason) {
				t.Errorf("PR comments after PR %s = %v, want 1 in-place comment with %s", endKind, comments, wantReason)
			}
		})
	}
}
