package work_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/work"
)

func TestRegisterPodBindsOnce(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	in := work.WorkerInput{Name: "ignored", Kind: work.WorkerLocal, Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}}}
	pod := work.Pod{Sandbox: "worker-a1", Key: "item-1/o/r", UID: "uid-1", IP: "10.244.1.12"}

	reg, err := svc.RegisterPod(ctx, in, pod)
	if err != nil {
		t.Fatalf("RegisterPod: %v", err)
	}
	w, cred, proxyToken := reg.Worker, reg.Credential, reg.ModelProxyToken
	if w.Name != "worker-a1" || w.Kind != work.WorkerCluster {
		t.Errorf("worker = %s %s, want the sandbox's name, kind cluster, whatever the worker asked for", w.Name, w.Kind)
	}
	if !strings.HasPrefix(cred, work.CredentialPrefix) || len(cred) < 40 {
		t.Errorf("credential = %q, want a long random %s... secret", cred, work.CredentialPrefix)
	}
	if !strings.HasPrefix(proxyToken, work.ModelProxyPrefix) || len(proxyToken) < 40 {
		t.Errorf("model proxy token = %q, want a long random %s... secret", proxyToken, work.ModelProxyPrefix)
	}
	var storedCred, storedProxy []byte
	var storedIP string
	if err := pool.QueryRow(ctx, `SELECT credential_hash, model_proxy_hash, pod_ip FROM worker_credentials WHERE worker_id = $1`, w.ID).Scan(&storedCred, &storedProxy, &storedIP); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(storedCred), cred) || len(storedCred) != 32 {
		t.Errorf("stored credential is %d bytes, want only its sha256", len(storedCred))
	}
	if strings.Contains(string(storedProxy), proxyToken) || len(storedProxy) != 32 {
		t.Errorf("stored model proxy token is %d bytes, want only its sha256", len(storedProxy))
	}
	if storedIP != "10.244.1.12" {
		t.Errorf("stored pod_ip = %q, want 10.244.1.12", storedIP)
	}

	got, err := svc.WorkerByCredential(ctx, cred)
	if err != nil || got != (work.WorkerPrincipal{ID: w.ID, SandboxKey: "item-1/o/r"}) {
		t.Errorf("WorkerByCredential = %+v, %v; want worker-a1 bound to item-1/o/r", got, err)
	}

	// The same pod cannot register again: a session that reads the token
	// file after the worker registered gets nothing from it.
	if _, err := svc.RegisterPod(ctx, in, pod); !errors.Is(err, work.ErrAlreadyRegistered) {
		t.Errorf("second RegisterPod from the same pod = %v, want ErrAlreadyRegistered", err)
	}
	if _, err := svc.WorkerByCredential(ctx, cred); err != nil {
		t.Errorf("the refused registration revoked the first credential: %v", err)
	}

	// A new pod for the same sandbox replaces the binding and the credential.
	reg2, err := svc.RegisterPod(ctx, in, work.Pod{Sandbox: "worker-a1", Key: "item-1/o/r", UID: "uid-2", IP: "10.244.1.20"})
	if err != nil {
		t.Fatalf("RegisterPod from a new pod: %v", err)
	}
	cred2 := reg2.Credential
	if _, err := svc.WorkerByCredential(ctx, cred); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("old pod's credential = %v, want ErrNotFound", err)
	}
	if _, err := svc.WorkerByCredential(ctx, cred2); err != nil {
		t.Errorf("new pod's credential: %v", err)
	}

	for _, bad := range []string{"", work.CredentialPrefix, work.CredentialPrefix + "forged", cred2 + "x"} {
		if _, err := svc.WorkerByCredential(ctx, bad); !errors.Is(err, work.ErrNotFound) {
			t.Errorf("WorkerByCredential(%q) = %v, want ErrNotFound", bad, err)
		}
	}

	// A worker marked gone has lost its credential.
	if _, err := pool.Exec(ctx, `UPDATE workers SET state = 'gone' WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByCredential(ctx, cred2); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("gone worker's credential = %v, want ErrNotFound", err)
	}
}

func TestWorkerByModelProxyTokenRejectsBadPrefixWithoutDB(t *testing.T) {
	// A nil pool still rejects anything without ModelProxyPrefix before
	// touching Postgres.
	svc := work.New(nil)
	for _, bad := range []string{"", "fwc_abc", "fat_abc", "sk-ant-abc", "fmp"} {
		if _, err := svc.WorkerByModelProxyToken(t.Context(), bad); !errors.Is(err, work.ErrNotFound) {
			t.Errorf("WorkerByModelProxyToken(%q) = %v, want ErrNotFound", bad, err)
		}
	}
}

func TestWorkerByModelProxyTokenRequiresLiveSessionStep(t *testing.T) {
	ctx := t.Context()
	svc, pool := newService(t)
	it := mustCreate(t, svc, work.NewItem{Title: "add feature", Repos: []string{"o/r"}})
	if _, err := svc.StartReady(ctx, []string{"claude-code"}, 10); err != nil {
		t.Fatal(err)
	}
	sandboxKey := it.ID + "/o/r"
	reg, err := svc.RegisterPod(ctx, work.WorkerInput{Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}}},
		work.Pod{Sandbox: "worker-p1", Key: sandboxKey, UID: "uid-1", IP: "10.244.2.5"})
	if err != nil {
		t.Fatal(err)
	}
	w, proxyTok := reg.Worker, reg.ModelProxyToken

	// No step claimed yet -> refused.
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("before claiming any step: got %v, want ErrNotFound", err)
	}

	// Workspace step is running -> not a session step -> refused.
	ws := mustClaim(t, svc, w.ID, "o/r/workspace")
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("during workspace step: got %v, want ErrNotFound", err)
	}
	if _, err := svc.ReportStepResult(ctx, ws.Step.ID, w.ID, succeed(`{"branch":"b"}`)); err != nil {
		t.Fatal(err)
	}

	// Implement step is running -> allowed!
	impl := mustClaim(t, svc, w.ID, "o/r/implement")
	got, err := svc.WorkerByModelProxyToken(ctx, proxyTok)
	if err != nil || got != (work.ModelProxyPrincipal{WorkerID: w.ID, SandboxKey: sandboxKey, PodIP: "10.244.2.5"}) {
		t.Fatalf("during implement step: got %+v, %v; want principal for worker-p1", got, err)
	}

	// Wrong token shape or forged token -> refused even while implement runs.
	for _, bad := range []string{"", reg.Credential, work.ModelProxyPrefix + "forged", proxyTok + "x"} {
		if _, err := svc.WorkerByModelProxyToken(ctx, bad); !errors.Is(err, work.ErrNotFound) {
			t.Errorf("WorkerByModelProxyToken(%q) during implement = %v, want ErrNotFound", bad, err)
		}
	}

	// Finish implement -> immediately revoked before gate is even claimed.
	if _, err := svc.ReportStepResult(ctx, impl.Step.ID, w.ID, succeed(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("after implement finished: got %v, want ErrNotFound", err)
	}

	// Gate step is running -> refused (closes the gate-worktree leak!).
	gate := mustClaim(t, svc, w.ID, "o/r/gate-1")
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("during gate step: got %v, want ErrNotFound", err)
	}
	if _, err := svc.ReportStepResult(ctx, gate.Step.ID, w.ID, succeed(`{"verdict":"pass"}`)); err != nil {
		t.Fatal(err)
	}

	// Advance through secret_scan and open_pr to reach review and fix steps.
	for _, key := range []string{"o/r/secret_scan", "o/r/open_pr"} {
		c := mustClaim(t, svc, w.ID, key)
		if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
			t.Fatalf("during %s step: got %v, want ErrNotFound", key, err)
		}
		if _, err := svc.ReportStepResult(ctx, c.Step.ID, w.ID, fakeResult(c)); err != nil {
			t.Fatal(err)
		}
	}

	// Review step -> allowed!
	rev := mustClaim(t, svc, w.ID, "o/r/review-1")
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); err != nil {
		t.Fatalf("during review step: %v", err)
	}
	// Report changes so fix-1 becomes runnable.
	if _, err := svc.ReportStepResult(ctx, rev.Step.ID, w.ID, succeed(`{"verdict":"changes","findings":"fix it"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("after review finished: got %v, want ErrNotFound", err)
	}

	// Fix step -> allowed!
	fix := mustClaim(t, svc, w.ID, "o/r/fix-1")
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); err != nil {
		t.Fatalf("during fix step: %v", err)
	}

	// Expired lease on the running fix step -> refused!
	if _, err := pool.Exec(ctx, `UPDATE work_steps SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, fix.Step.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("with expired lease: got %v, want ErrNotFound", err)
	}

	// Restore lease, then mark worker gone -> refused!
	if _, err := pool.Exec(ctx, `UPDATE work_steps SET lease_expires_at = now() + interval '5 minutes' WHERE id = $1`, fix.Step.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); err != nil {
		t.Fatalf("after restoring lease: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE workers SET state = 'gone' WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WorkerByModelProxyToken(ctx, proxyTok); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("when worker is gone: got %v, want ErrNotFound", err)
	}
}

func TestRegisterPodValidates(t *testing.T) {
	svc, _ := newService(t)
	for _, pod := range []work.Pod{
		{Key: "k", UID: "u"},
		{Sandbox: "s", UID: "u"},
		{Sandbox: "s", Key: "k"},
	} {
		if _, err := svc.RegisterPod(context.Background(), work.WorkerInput{}, pod); !errors.Is(err, work.ErrInvalid) {
			t.Errorf("RegisterPod(%+v) = %v, want ErrInvalid", pod, err)
		}
	}
}
