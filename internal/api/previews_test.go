package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

func TestSandboxViewTrimsPreviewSuffix(t *testing.T) {
	v := viewOf(sandbox.Sandbox{
		Name: "worker-prev1",
		Key:  "b2e9c0de-0000-4000-8000-000000000001/o/web/preview",
	})
	if v.Repo != "o/web" {
		t.Errorf("Repo = %q, want %q", v.Repo, "o/web")
	}
}

func TestReportPreviewExcludedOnPublicListener(t *testing.T) {
	h := New(Config{
		Work:                work.New(nil),
		Ready:               func(context.Context) error { return nil },
		Token:               "shared",
		Logger:              slog.New(slog.DiscardHandler),
		ExcludeWorkerRoutes: true,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/steps/s1/preview", strings.NewReader(`{"worker_id":"w1","port":3000,"state":"ready"}`))
	req.Header.Set("Authorization", "Bearer shared")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("POST /api/v1/steps/s1/preview with ExcludeWorkerRoutes = %d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestReportPreviewRejectsInvalidTTLUnit(t *testing.T) {
	h := New(Config{
		Work:   work.New(nil),
		Ready:  func(context.Context) error { return nil },
		Token:  "shared",
		Logger: slog.New(slog.DiscardHandler),
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/steps/s1/preview", strings.NewReader(`{"worker_id":"w1","port":3000,"state":"ready","ttl":"not-a-duration"}`))
	req.Header.Set("Authorization", "Bearer shared")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("POST /api/v1/steps/s1/preview with bad ttl = %d %s, want 422", rec.Code, rec.Body.String())
	}
}

func TestPreviewAPILifecycle(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	fakeHost := &codehost.Fake{
		Files: map[string]string{
			repoconfig.Path: "gate = \"make check\"\n\n[preview]\ncommand = \"make preview\"\nport = 3000\nready_path = \"/healthz\"\nttl = \"4h\"\n",
		},
	}
	svc := work.New(pool).WithConfigs(work.Configs{
		Host: func(context.Context, string) (codehost.Host, error) { return fakeHost, nil },
	})
	identities := map[string]sandbox.Identity{}
	srv := httptest.NewServer(New(Config{
		Work:          svc,
		Ready:         func(context.Context) error { return nil },
		Token:         "shared",
		Logger:        slog.New(slog.DiscardHandler),
		PreviewDomain: "preview.factory.test",
		IdentifyWorker: func(_ context.Context, bearer string) (sandbox.Identity, error) {
			id, ok := identities[bearer]
			if !ok {
				return sandbox.Identity{}, fmt.Errorf("%w: bad sa token", sandbox.ErrUnauthenticated)
			}
			return id, nil
		},
	}))
	t.Cleanup(srv.Close)

	// Enqueue item and advance to preview step.
	res, err := svc.Upsert(ctx, work.NewItem{Title: "Preview API test", Repos: []string{"o/web"}}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID
	if _, err := svc.StartReady(ctx, []string{"claude-code"}, 10); err != nil {
		t.Fatal(err)
	}
	chainW, err := svc.RegisterWorker(ctx, work.WorkerInput{
		Name: "chain-w", Kind: work.WorkerCluster, Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		cl, ok, err := svc.ClaimStep(ctx, chainW.ID, itemID+"/o/web")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		out := work.StepResult{Outcome: work.StepSucceeded, Result: json.RawMessage(`{"verdict":"pass"}`)}
		if cl.Step.Kind == plan.OpenPR {
			out.Outputs = []work.OutputInput{{Repo: "o/web", Kind: work.KindPullRequest, URL: "https://codehost.test/o/web/pull/1", Branch: "feat/x", Status: work.OutputOpen}}
		}
		if _, err := svc.ReportStepResult(ctx, cl.Step.ID, chainW.ID, out); err != nil {
			t.Fatal(err)
		}
		if cl.Step.Kind == plan.OpenPR {
			break
		}
	}

	// Register preview pod via HTTP API so pod_name is persisted via RegisterPod.
	identities["sa-prev"] = sandbox.Identity{
		Sandbox: "worker-prev1",
		Key:     itemID + "/o/web/preview",
		Pod:     "worker-prev1-abc",
		PodUID:  "uid-prev-1",
		PodIP:   "10.244.0.88",
	}
	regReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/workers", strings.NewReader(`{"capabilities":{"harnesses":["claude-code"]}}`))
	regReq.Header.Set("Authorization", "Bearer sa-prev")
	regResp, err := http.DefaultClient.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	defer regResp.Body.Close()
	var reg struct {
		ID         string `json:"id"`
		Credential string `json:"credential"`
	}
	if err := json.NewDecoder(regResp.Body).Decode(&reg); err != nil {
		t.Fatal(err)
	}

	cl, ok, err := svc.ClaimStep(ctx, reg.ID, itemID+"/o/web/preview")
	if err != nil || !ok {
		t.Fatalf("ClaimStep preview = %v, %v", ok, err)
	}

	// Worker reports ready via worker credential.
	repReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/steps/"+cl.Step.ID+"/preview",
		strings.NewReader(`{"worker_id":"`+reg.ID+`","port":3000,"branch":"feat/x","commit_sha":"abc1234","state":"ready"}`))
	repReq.Header.Set("Authorization", "Bearer "+reg.Credential)
	repResp, err := http.DefaultClient.Do(repReq)
	if err != nil {
		t.Fatal(err)
	}
	defer repResp.Body.Close()
	if repResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /steps/{id}/preview = %d, want 200", repResp.StatusCode)
	}
	var reported work.Preview
	if err := json.NewDecoder(repResp.Body).Decode(&reported); err != nil {
		t.Fatal(err)
	}
	if reported.PodName != "worker-prev1-abc" || reported.URL != "https://worker-prev1-abc.preview.factory.test" {
		t.Fatalf("reported = %+v", reported)
	}

	// GET /api/v1/work/{id}/previews returns the preview.
	getReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/work/"+itemID+"/previews", nil)
	getReq.Header.Set("Authorization", "Bearer shared")
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	defer getResp.Body.Close()
	var listed struct {
		Previews []work.Preview `json:"previews"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Previews) != 1 || listed.Previews[0].State != work.PreviewReady {
		t.Fatalf("listed = %+v", listed)
	}

	// POST /api/v1/work/{id}/previews/stop stops it.
	stopReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/work/"+itemID+"/previews/stop", strings.NewReader(`{"reason":"done reviewing"}`))
	stopReq.Header.Set("Authorization", "Bearer shared")
	stopResp, err := http.DefaultClient.Do(stopReq)
	if err != nil {
		t.Fatal(err)
	}
	defer stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("POST stop = %d, want 200", stopResp.StatusCode)
	}

	// POST /api/v1/work/{id}/previews/start resets the preview step.
	startReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/work/"+itemID+"/previews/start", nil)
	startReq.Header.Set("Authorization", "Bearer shared")
	startResp, err := http.DefaultClient.Do(startReq)
	if err != nil {
		t.Fatal(err)
	}
	defer startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("POST start = %d, want 200", startResp.StatusCode)
	}
}
