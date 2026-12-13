package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/harness"
	"github.com/autobutler-org/factory/internal/plan"
)

// buildPreviewHelper compiles a tiny Go program that simulates a preview server
// in several modes (http, tcp, exit-early, crash-after-ready, hang) so tests
// run without depending on python, nc, or shell networking tools.
func buildPreviewHelper(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, "previewapp")
	const code = `package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"time"
)

func main() {
	mode := "http"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	port := os.Getenv("PORT")
	host := os.Getenv("HOST")
	fmt.Printf("previewapp mode=%s host=%s port=%s\n", mode, host, port)

	if pidFile := ""; len(os.Args) > 2 {
		pidFile = os.Args[2]
		child := exec.Command("sleep", "300")
		if err := child.Start(); err == nil {
			_ = os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			_ = os.Rename(pidFile+".tmp", pidFile)
		}
	}

	switch mode {
	case "exit-early":
		fmt.Fprintln(os.Stderr, "boom before ready")
		os.Exit(1)
	case "hang":
		select {}
	case "tcp":
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for {
			conn, err := ln.Accept()
			if err == nil {
				_ = conn.Close()
			}
		}
	case "http", "crash-after-ready":
		var hits atomic.Int32
		readyCh := make(chan struct{}, 1)
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			if hits.Add(1) == 1 && mode == "http" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			select {
			case readyCh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if mode == "crash-after-ready" {
			go func() {
				<-readyCh
				time.Sleep(150 * time.Millisecond)
				fmt.Fprintln(os.Stderr, "unexpected crash")
				os.Exit(2)
			}()
		}
		if err := http.Serve(ln, mux); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		os.Exit(3)
	}
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build preview helper: %v: %s", err, out)
	}
	return bin
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type previewFixture struct {
	t       *testing.T
	origin  string
	head    string
	e       *executor
	output  *bytes.Buffer
	mu      sync.Mutex
	reports []PreviewReport
	stages  []string
	readyCh chan struct{}
}

func newPreviewFixture(t *testing.T, configTOML string) *previewFixture {
	t.Helper()
	pf := &previewFixture{
		t:       t,
		output:  &bytes.Buffer{},
		readyCh: make(chan struct{}, 1),
	}
	pf.origin = newOrigin(t, map[string]string{
		"README.md":            "hello\n",
		".factory/config.toml": configTOML,
	})
	// Push testBranch to origin so preview checks out a pushed branch.
	seed := t.TempDir()
	git(t, seed, "clone", "-q", filepath.Join(pf.origin, testRepo+".git"), ".")
	git(t, seed, "checkout", "-q", "-b", testBranch)
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("preview me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "add feature")
	git(t, seed, "push", "-q", "origin", testBranch)
	pf.head = git(t, seed, "rev-parse", "HEAD")

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/work/{id}/codehost-token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"repo":"o/r","token":"` + testToken + `"}`))
	})
	mux.HandleFunc("POST /api/v1/steps/{id}/stage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stage string `json:"stage"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		pf.mu.Lock()
		pf.stages = append(pf.stages, body.Stage)
		pf.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /api/v1/steps/{id}/preview", func(w http.ResponseWriter, r *http.Request) {
		var req PreviewReport
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pf.mu.Lock()
		pf.reports = append(pf.reports, req)
		pf.mu.Unlock()
		if req.State == "ready" {
			select {
			case pf.readyCh <- struct{}{}:
			default:
			}
		}
		_, _ = w.Write([]byte(`{}`))
	})

	client := &Client{URL: serve(t, mux)}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	pf.e = &executor{
		workerID:  "w1",
		git:       gitBin,
		exhausted: map[string]bool{},
		cfg: Config{
			Client:    client,
			WorkDir:   t.TempDir(),
			GitURL:    "file://" + pf.origin,
			Harnesses: []harness.Harness{&harness.Fake{}},
			Host: func(string, func(context.Context) (string, error)) codehost.Host {
				return &codehost.Fake{Repo: testRepo}
			},
			IdleLimit:           DefaultIdleLimit,
			Output:              pf.output,
			Log:                 testLogger(t),
			previewReadyTimeout: 5 * time.Second,
			previewPollInterval: 50 * time.Millisecond,
		},
	}
	return pf
}

func (pf *previewFixture) claim() Claim {
	params, _ := json.Marshal(map[string]any{"repo": testRepo})
	wsRes, _ := json.Marshal(workspaceResult{Branch: testBranch, Base: "main", Head: pf.head})
	return Claim{
		Step: Step{
			ID:         "step-prev",
			Key:        testRepo + "/preview",
			Kind:       plan.Preview,
			Params:     params,
			SandboxKey: testKey + "/preview",
		},
		Item:    Item{ID: "b2e9c0de-0000-4000-8000-000000000001", Title: "Add feature", Repos: []string{testRepo}},
		Results: map[string]json.RawMessage{testRepo + "/workspace": wsRes},
	}
}

func TestPreviewHTTPReadinessAndShutdown(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cfg := fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\nready_path = \"/healthz\"\nttl = \"2h\"\n",
		fmt.Sprintf("%s http %s", bin, pidFile), port)

	pf := newPreviewFixture(t, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan outcome, 1)
	go func() {
		done <- pf.e.run(ctx, pf.claim())
	}()

	select {
	case <-pf.readyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("preview did not report ready")
	}

	// Verify starting -> ready reports and stages.
	pf.mu.Lock()
	reports := append([]PreviewReport(nil), pf.reports...)
	stages := append([]string(nil), pf.stages...)
	pf.mu.Unlock()

	if len(reports) != 2 {
		t.Fatalf("reports = %+v, want 2 (starting and ready)", reports)
	}
	if reports[0].State != "starting" || reports[1].State != "ready" {
		t.Errorf("report states = %q -> %q, want starting -> ready", reports[0].State, reports[1].State)
	}
	if reports[1].Port != port || reports[1].Branch != testBranch || reports[1].CommitSHA != pf.head || reports[1].TTL != "2h0m0s" {
		t.Errorf("ready report = %+v, want port=%d branch=%s sha=%s ttl=2h0m0s", reports[1], port, testBranch, pf.head)
	}
	if len(stages) < 1 || stages[0] != stagePreviewStarting {
		t.Errorf("stages = %v, want %s", stages, stagePreviewStarting)
	}

	// Read child PID before canceling to verify process-group teardown.
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				childPID = n
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("child.pid was never written")
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("preview did not stop on context cancel")
	}

	goneDeadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH) {
		if time.Now().After(goneDeadline) {
			t.Fatalf("preview child pid %d survived cancellation", childPID)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(pf.output.String(), fmt.Sprintf("host=0.0.0.0 port=%d", port)) {
		t.Errorf("preview output = %q, want HOST=0.0.0.0 PORT=%d", pf.output.String(), port)
	}
}

func TestPreviewTCPReadiness(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	cfg := fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\n", bin+" tcp", port)

	pf := newPreviewFixture(t, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan outcome, 1)
	go func() {
		done <- pf.e.run(ctx, pf.claim())
	}()

	select {
	case <-pf.readyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("TCP preview did not report ready")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("TCP preview did not stop")
	}
}

func TestPreviewFailsWhenProcessExitsBeforeReady(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	cfg := fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\nready_path = \"/healthz\"\n", bin+" exit-early", port)

	pf := newPreviewFixture(t, cfg)
	out := pf.e.run(t.Context(), pf.claim())
	rep := out.report()
	if rep.Outcome != "failed" || rep.Retryable {
		t.Fatalf("outcome = %+v, want non-retryable failed", rep)
	}
	if !strings.Contains(rep.Reason, "before becoming ready") {
		t.Errorf("reason = %q, want mention of exiting before ready", rep.Reason)
	}
}

func TestPreviewFailsOnStartupTimeout(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	cfg := fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\n", bin+" hang", port)

	pf := newPreviewFixture(t, cfg)
	pf.e.cfg.previewReadyTimeout = 250 * time.Millisecond
	out := pf.e.run(t.Context(), pf.claim())
	rep := out.report()
	if rep.Outcome != "failed" || rep.Retryable {
		t.Fatalf("outcome = %+v, want non-retryable failed on startup timeout", rep)
	}
	if !strings.Contains(rep.Reason, "did not become ready") {
		t.Errorf("reason = %q, want startup timeout message", rep.Reason)
	}
}

func TestPreviewFailsWhenProcessCrashesAfterReady(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	cfg := fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\nready_path = \"/healthz\"\n", bin+" crash-after-ready", port)

	pf := newPreviewFixture(t, cfg)
	out := pf.e.run(t.Context(), pf.claim())
	rep := out.report()
	if rep.Outcome != "failed" || rep.Retryable {
		t.Fatalf("outcome = %+v, want non-retryable failed after crash", rep)
	}
	if !strings.Contains(rep.Reason, "exited unexpectedly") {
		t.Errorf("reason = %q, want unexpected exit message", rep.Reason)
	}
}

func TestPreviewFailsWhenConfigMissing(t *testing.T) {
	pf := newPreviewFixture(t, "gate = \"true\"\n")
	out := pf.e.run(t.Context(), pf.claim())
	rep := out.report()
	if rep.Outcome != "failed" || rep.Retryable {
		t.Fatalf("outcome = %+v, want non-retryable failed when [preview] is absent", rep)
	}
}

func TestRunExitsCleanlyWhenPreviewLeaseDropped(t *testing.T) {
	bin := buildPreviewHelper(t)
	port := freePort(t)
	origin := newOrigin(t, map[string]string{
		"README.md":            "hello\n",
		".factory/config.toml": fmt.Sprintf("gate = \"true\"\n\n[preview]\ncommand = %q\nport = %d\n", bin+" tcp", port),
	})
	seed := t.TempDir()
	git(t, seed, "clone", "-q", filepath.Join(origin, testRepo+".git"), ".")
	git(t, seed, "checkout", "-q", "-b", testBranch)
	git(t, seed, "commit", "-q", "--allow-empty", "-m", "branch")
	git(t, seed, "push", "-q", "origin", testBranch)
	head := git(t, seed, "rev-parse", "HEAD")

	var mu sync.Mutex
	held := true
	readyCh := make(chan struct{}, 1)
	var reportedResult bool

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/workers", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"w1"}`))
	})
	mux.HandleFunc("POST /api/v1/workers/w1/heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		h := held
		mu.Unlock()
		if h {
			_, _ = w.Write([]byte(`{"held":["s1"],"lease_seconds":3}`))
			return
		}
		_, _ = w.Write([]byte(`{"held":[],"lease_seconds":3}`))
	})
	claims := 0
	mux.HandleFunc("POST /api/v1/workers/w1/claim", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		claims++
		c := claims
		mu.Unlock()
		if c > 1 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = fmt.Fprintf(w, `{"step":{"id":"s1","key":"o/r/preview","kind":"preview","params":{"repo":"o/r"},"sandbox_key":"%s/preview"},"item":{"id":"i1","title":"t","repos":["o/r"]},"results":{"o/r/workspace":{"branch":"%s","base":"main","head":"%s"}},"outputs":[]}`, testKey, testBranch, head)
	})
	mux.HandleFunc("POST /api/v1/work/{id}/codehost-token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"repo":"o/r","token":"` + testToken + `"}`))
	})
	mux.HandleFunc("POST /api/v1/steps/s1/stage", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /api/v1/steps/s1/preview", func(w http.ResponseWriter, r *http.Request) {
		var req PreviewReport
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.State == "ready" {
			select {
			case readyCh <- struct{}{}:
			default:
			}
		}
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /api/v1/steps/s1/result", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		reportedResult = true
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})

	cfg := runConfig(t, serve(t, mux), &codehost.Fake{Repo: testRepo})
	cfg.GitURL = "file://" + origin
	cfg.previewReadyTimeout = 5 * time.Second
	cfg.previewPollInterval = 50 * time.Millisecond

	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), cfg) }()

	select {
	case <-readyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("preview did not become ready")
	}

	// Drop the step from heartbeat (simulating stop/expire/restart).
	mu.Lock()
	held = false
	mu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after preview lease dropped", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not exit after preview lease dropped")
	}
	mu.Lock()
	gotResult := reportedResult
	mu.Unlock()
	if gotResult {
		t.Error("worker reported a step result after losing preview lease; want none")
	}
}
