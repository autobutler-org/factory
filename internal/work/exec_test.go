package work_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

func TestExecSessionsAreRecorded(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	admin := work.Actor{Kind: work.ActorUser, ID: "token:admin"}
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a", "o/b"}})

	// Nothing to exec into before a cluster worker holds a step.
	if _, err := svc.StartExec(ctx, item.ID, "", []string{"sh"}, true, admin); !errors.Is(err, work.ErrNoSandbox) {
		t.Fatalf("ready item: %v, want ErrNoSandbox", err)
	}
	a, b := register(t, svc, "worker-aaa"), register(t, svc, "worker-bbb")
	mustClaim(t, svc, a.ID, "o/a/workspace")

	name, err := svc.StartExec(ctx, item.ID, "", []string{"ls", "-la"}, false, admin)
	if err != nil || name != "worker-aaa" {
		t.Fatalf("start: %q %v", name, err)
	}
	e := finalEvent(t, svc, item.ID)
	var started struct {
		Sandbox string   `json:"sandbox"`
		Command []string `json:"command"`
		TTY     bool     `json:"tty"`
	}
	_ = json.Unmarshal(e.Payload, &started)
	if e.Type != work.EventExecStarted || e.ActorID != admin.ID || started.Sandbox != "worker-aaa" || len(started.Command) != 2 || started.TTY {
		t.Fatalf("started event: %+v %+v", e, started)
	}
	if err := svc.EndExec(ctx, item.ID, name, 90*time.Second, 2, "", admin); err != nil {
		t.Fatal(err)
	}
	e = finalEvent(t, svc, item.ID)
	var ended struct {
		Sandbox  string  `json:"sandbox"`
		Duration float64 `json:"duration_seconds"`
		ExitCode int     `json:"exit_code"`
	}
	_ = json.Unmarshal(e.Payload, &ended)
	if e.Type != work.EventExecEnded || e.ActorID != admin.ID || ended.Sandbox != name || ended.Duration != 90 || ended.ExitCode != 2 {
		t.Fatalf("ended event: %+v %+v", e, ended)
	}

	// With two sandboxes the caller must choose one of them.
	mustClaim(t, svc, b.ID, "o/b/workspace")
	if _, err := svc.StartExec(ctx, item.ID, "", []string{"sh"}, true, admin); !errors.Is(err, work.ErrInvalid) {
		t.Fatalf("two sandboxes, none chosen: %v, want ErrInvalid", err)
	}
	if name, err := svc.StartExec(ctx, item.ID, "worker-bbb", []string{"sh"}, true, admin); err != nil || name != "worker-bbb" {
		t.Fatalf("chosen: %q %v", name, err)
	}
	if _, err := svc.StartExec(ctx, item.ID, "worker-zzz", []string{"sh"}, true, admin); !errors.Is(err, work.ErrNoSandbox) {
		t.Fatalf("a sandbox that does not hold the item: %v, want ErrNoSandbox", err)
	}

	// A local claim has no sandbox.
	if _, err := svc.Steal(ctx, item.ID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartExec(ctx, item.ID, "", []string{"sh"}, true, admin); !errors.Is(err, work.ErrNoSandbox) {
		t.Fatalf("locally held: %v, want ErrNoSandbox", err)
	}
	if _, err := svc.StartExec(ctx, item.ID, "", nil, true, admin); !errors.Is(err, work.ErrInvalid) {
		t.Fatalf("no command: %v, want ErrInvalid", err)
	}
}
