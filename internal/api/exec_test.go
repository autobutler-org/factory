package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

// exitRuntime is the fake runtime whose commands named "fail" exit 3, as
// Kubernetes reports a nonzero exit.
type exitRuntime struct{ *sandbox.Fake }

type exitStatus int

func (e exitStatus) Error() string   { return "command terminated with non-zero exit code" }
func (e exitStatus) ExitStatus() int { return int(e) }

func (r exitRuntime) Exec(ctx context.Context, name string, req sandbox.ExecRequest) error {
	if req.Command[0] == "fail" {
		return exitStatus(3)
	}
	return r.Fake.Exec(ctx, name, req)
}

// syncBuffer is a log sink safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestExecSessions(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	rt := sandbox.NewFake()
	logs := &syncBuffer{}
	srv := httptest.NewServer(api.New(api.Config{
		Work: svc, Ready: func(context.Context) error { return nil }, Token: token,
		Logger: slog.New(slog.NewTextHandler(logs, nil)), Sandboxes: exitRuntime{rt},
	}))
	t.Cleanup(srv.Close)
	tokenFor := func(name string, role auth.Role) *apiclient.Client {
		_, secret, err := svc.CreateToken(ctx, work.TokenInput{Name: name, Scopes: role.Scopes(), CreatedBy: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return &apiclient.Client{URL: srv.URL, Token: func() (string, error) { return secret, nil }}
	}
	admin, operator := tokenFor("boss", auth.Admin), tokenFor("dev", auth.Operator)

	res, err := svc.Upsert(ctx, work.NewItem{Title: "t", Repos: []string{"o/a"}}, work.Actor{Kind: work.ActorUser, ID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Item.ID
	var apiErr *apiclient.Error

	// Nothing works the item yet.
	if _, err := admin.Exec(ctx, id, apiclient.ExecOptions{}); !errors.As(err, &apiErr) || apiErr.Code != "no_sandbox" {
		t.Fatalf("before any worker: %v, want no_sandbox", err)
	}

	worker, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "worker-abc", Kind: work.WorkerCluster})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := svc.ClaimStep(ctx, worker.ID, ""); err != nil || !ok {
		t.Fatalf("claim a step: %v %v", ok, err)
	}
	if _, err := rt.Ensure(ctx, "worker-abc", id+"/o/a", ""); err != nil {
		t.Fatal(err)
	}

	// A pending sandbox cannot be entered.
	if _, err := admin.Exec(ctx, id, apiclient.ExecOptions{}); !errors.As(err, &apiErr) || apiErr.Code != "no_sandbox" {
		t.Fatalf("pending sandbox: %v, want no_sandbox", err)
	}
	rt.SetPhase("worker-abc", sandbox.PhaseRunning)

	// An operator is refused, and the refusal is logged.
	if _, err := operator.Exec(ctx, id, apiclient.ExecOptions{}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.Code != "insufficient_scope" {
		t.Fatalf("operator: %v, want 403 insufficient_scope", err)
	}
	if l := logs.String(); !strings.Contains(l, "refused: insufficient scope") || !strings.Contains(l, "principal=token:dev") || !strings.Contains(l, "/exec") {
		t.Errorf("the refusal was not logged: %s", l)
	}

	// An admin runs a command with input; the output comes back.
	var out bytes.Buffer
	got, err := admin.Exec(ctx, id, apiclient.ExecOptions{Command: []string{"cat"}, Stdin: strings.NewReader("hello\n"), Stdout: &out})
	if err != nil || got.ExitCode != 0 || got.Error != "" {
		t.Fatalf("exec: %+v %v", got, err)
	}
	if out.String() != "worker-abc: cat\nhello\n" {
		t.Errorf("output = %q", out.String())
	}
	// A shell by default, and the command's exit code comes back.
	out.Reset()
	if got, err := admin.Exec(ctx, id, apiclient.ExecOptions{TTY: true, Stdout: &out}); err != nil || got.ExitCode != 0 || out.String() != "worker-abc: /bin/sh\n" {
		t.Fatalf("default shell: %+v %v %q", got, err, out.String())
	}
	if got, err := admin.Exec(ctx, id, apiclient.ExecOptions{Command: []string{"fail"}}); err != nil || got.ExitCode != 3 {
		t.Fatalf("failing command: %+v %v", got, err)
	}

	// A client that goes away ends the session on the server.
	never, _ := io.Pipe()
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := admin.Exec(short, id, apiclient.ExecOptions{Command: []string{"cat"}, Stdin: never, Stdout: io.Discard}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled session: %v, want the deadline", err)
	}
	for i := 0; ; i++ {
		events, _ := svc.Events(ctx, id)
		if last := events[len(events)-1]; last.Type == work.EventExecEnded && strings.Contains(string(last.Payload), `"error"`) {
			break
		}
		if i == 50 {
			t.Fatal("the server did not end the session after the client went away")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A sandbox of another item is never entered, even when a worker of
	// that name holds the step.
	rt.SetPhase("worker-abc", sandbox.PhaseRunning)
	if err := rt.Destroy(ctx, "worker-abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Ensure(ctx, "worker-abc", "00000000-0000-4000-8000-000000000000/o/a", ""); err != nil {
		t.Fatal(err)
	}
	rt.SetPhase("worker-abc", sandbox.PhaseRunning)
	if _, err := admin.Exec(ctx, id, apiclient.ExecOptions{}); !errors.As(err, &apiErr) || apiErr.Code != "no_sandbox" {
		t.Fatalf("another item's sandbox: %v, want no_sandbox", err)
	}

	// Every session is in the history with who, start and end.
	events, err := svc.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var sessions []db.WorkEvent
	for _, e := range events {
		if e.Type == work.EventExecStarted || e.Type == work.EventExecEnded {
			sessions = append(sessions, e)
		}
	}
	// pending, cat, sh, fail, canceled, another item's: six sessions began.
	if len(sessions) != 12 {
		t.Fatalf("%d exec events, want 12: %+v", len(sessions), sessions)
	}
	for i, e := range sessions {
		want := work.EventExecStarted
		if i%2 == 1 {
			want = work.EventExecEnded
		}
		var p struct {
			Sandbox  string   `json:"sandbox"`
			ExitCode *int     `json:"exit_code"`
			Duration *float64 `json:"duration_seconds"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		if e.Type != want || e.ActorKind != work.ActorUser || e.ActorID != "token:boss" || p.Sandbox != "worker-abc" ||
			(want == work.EventExecEnded && (p.ExitCode == nil || p.Duration == nil)) {
			t.Errorf("event %d: %+v %s", i, e, e.Payload)
		}
	}
}
