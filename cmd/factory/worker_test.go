package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkerRefusesBeforeRegistering(t *testing.T) {
	t.Setenv("FACTORY_URL", "")
	t.Setenv("FACTORY_SANDBOX", "")
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "help", args: []string{"--help"}},
		{name: "extra argument", args: []string{"--url", "http://x", "now"}, wantCode: 2, wantStderr: "unexpected argument"},
		{name: "no url", args: nil, wantCode: 2, wantStderr: "set --url"},
		{name: "unknown harness", args: []string{"--url", "http://x", "--harnesses", "gpt"}, wantCode: 2, wantStderr: `unknown harness "gpt"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(context.Background(), append([]string{"worker"}, tt.args...), &stdout, &stderr); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d (stderr %q)", got, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestWorkerSaysWhenNoHarnessCanRun(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var stderr bytes.Buffer
	if got := run(t.Context(), []string{"worker", "--url", "http://127.0.0.1:1"}, &bytes.Buffer{}, &stderr); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
	if !strings.Contains(stderr.String(), "claude-code") || !strings.Contains(stderr.String(), "install") {
		t.Errorf("stderr = %q, want each harness and how to fix it", stderr.String())
	}
}

func TestBearerReadsTheFileOnEveryRequest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	token := bearer(file)
	if _, err := token(); err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("missing file: %v, want an error naming it", err)
	}
	for _, want := range []string{"first", "second"} {
		if err := os.WriteFile(file, []byte(want+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := token(); err != nil || got != want {
			t.Errorf("token = %q, %v, want %q", got, err, want)
		}
	}
	t.Setenv("FACTORY_API_TOKEN", "from-env")
	if got, _ := bearer("")(); got != "from-env" {
		t.Errorf("env token = %q", got)
	}
}

func TestWorkerModelProxyAllowsLoggedOutClaude(t *testing.T) {
	dir := t.TempDir()
	claudeBin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\necho '{\"loggedIn\":false}'\nexit 1\n"
	if err := os.WriteFile(claudeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")

	// Without --model-proxy, logged-out claude fails the harness check.
	var stderr bytes.Buffer
	if got := run(t.Context(), []string{"worker", "--url", "http://127.0.0.1:1", "--harnesses", "claude-code"}, &bytes.Buffer{}, &stderr); got != 1 {
		t.Fatalf("without --model-proxy: exit code = %d, want 1", got)
	}
	if !strings.Contains(stderr.String(), "no agent harness can run") {
		t.Errorf("without --model-proxy: stderr = %q, want harness check failure", stderr.String())
	}

	// With --model-proxy, logged-out claude passes the harness check and moves on to registration.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"nope"}}`))
	}))
	t.Cleanup(srv.Close)
	stderr.Reset()
	if got := run(t.Context(), []string{"worker", "--url", srv.URL, "--harnesses", "claude-code", "--model-proxy"}, &bytes.Buffer{}, &stderr); got != 1 {
		t.Fatalf("with --model-proxy: exit code = %d, want 1", got)
	}
	if strings.Contains(stderr.String(), "no agent harness can run") {
		t.Errorf("with --model-proxy: stderr = %q, did not expect harness check failure", stderr.String())
	}
	if !strings.Contains(stderr.String(), "register") {
		t.Errorf("with --model-proxy: stderr = %q, want it to reach registration", stderr.String())
	}

	// With --model-proxy and no claude binary installed, harness check still fails.
	t.Setenv("PATH", t.TempDir())
	stderr.Reset()
	if got := run(t.Context(), []string{"worker", "--url", "http://127.0.0.1:1", "--harnesses", "claude-code", "--model-proxy"}, &bytes.Buffer{}, &stderr); got != 1 {
		t.Fatalf("missing claude with --model-proxy: exit code = %d, want 1", got)
	}
	if !strings.Contains(stderr.String(), "no agent harness can run") {
		t.Errorf("missing claude with --model-proxy: stderr = %q, want harness check failure", stderr.String())
	}
}

func TestSessionAgentServeAndPing(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "fsa-") //nolint:usetesting // Unix socket path must stay under macOS's 104-byte limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "exec.sock")

	// Ping before starting fails with exit 1 and actionable advice.
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"session-agent", "--ping", "--socket", sock}, &stdout, &stderr); code != 1 {
		t.Fatalf("ping before start = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "Check") {
		t.Errorf("ping failure stderr = %q, want next-step guidance", stderr.String())
	}

	// Start session-agent in background, wait for --ping to return 0, then cancel cleanly.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"session-agent", "--socket", sock}, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var pOut, pErr bytes.Buffer
		if run(t.Context(), []string{"session-agent", "--ping", "--socket", sock}, &pOut, &pErr) == 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("session-agent --ping never returned 0")
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("session-agent exit code after shutdown = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session-agent did not exit on context cancel")
	}
}
