package work_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/work"
)

func TestSignInWorksOnce(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	in := work.PendingSignIn{State: "state-1", Nonce: "n", Verifier: "v", ReturnTo: "/work/x"}
	if err := svc.StartSignIn(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := svc.TakeSignIn(ctx, "state-1")
	if err != nil || got != in {
		t.Fatalf("TakeSignIn = %+v, %v; want %+v", got, err, in)
	}
	if _, err := svc.TakeSignIn(ctx, "state-1"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("taking a state twice = %v, want ErrNotFound", err)
	}
	if err := svc.StartSignIn(ctx, work.PendingSignIn{State: "old", Nonce: "n", Verifier: "v", ReturnTo: "/"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sign_ins SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TakeSignIn(ctx, "old"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("an expired state = %v, want ErrNotFound", err)
	}
}

func TestSessions(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	id, err := svc.CreateSession(ctx, work.NewSession{Subject: "alice", Name: "alice@example.com", Scopes: auth.Operator.Scopes()}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := pool.QueryRow(ctx, `SELECT id_hash FROM sessions`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256([]byte(id)); !slices.Equal(stored, want[:]) || len(id) < 40 {
		t.Errorf("stored %x for a %d-character ID, want its SHA-256 only", stored, len(id))
	}
	p, err := svc.SessionPrincipal(ctx, id)
	if err != nil || p.Name != "alice@example.com" || !p.Allows(auth.ScopeWrite) || p.Allows(auth.ScopeAdmin) {
		t.Fatalf("SessionPrincipal = %+v, %v", p, err)
	}
	if _, err := svc.SessionPrincipal(ctx, "unknown"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("an unknown session = %v, want ErrNotFound", err)
	}
	if err := svc.EndSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SessionPrincipal(ctx, id); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("an ended session = %v, want ErrNotFound", err)
	}

	id, err = svc.CreateSession(ctx, work.NewSession{Subject: "bob", Name: "bob", Scopes: auth.Viewer.Scopes()}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SessionPrincipal(ctx, id); !errors.Is(err, work.ErrSessionExpired) {
		t.Errorf("an expired session = %v, want ErrSessionExpired", err)
	}
}
