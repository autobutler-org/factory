package work_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/work"
)

func TestPreviewAuthValidation(t *testing.T) {
	svc := work.New(nil)
	ctx := context.Background()

	if _, err := svc.CreatePreviewAuthCode(ctx, work.NewPreviewAuthCode{}, 0); !errors.Is(err, work.ErrInvalid) {
		t.Errorf("empty CreatePreviewAuthCode = %v, want ErrInvalid", err)
	}
	if _, err := svc.CreatePreviewSession(ctx, work.NewPreviewSession{}, 0); !errors.Is(err, work.ErrInvalid) {
		t.Errorf("empty CreatePreviewSession = %v, want ErrInvalid", err)
	}
	if _, err := svc.PreviewTargetByPod(ctx, ""); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("empty PreviewTargetByPod = %v, want ErrNotFound", err)
	}
	if _, err := svc.LatestActivePreview(ctx, "", "o/web"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("empty LatestActivePreview = %v, want ErrNotFound", err)
	}
	if _, err := svc.TakePreviewAuthCode(ctx, ""); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("empty TakePreviewAuthCode = %v, want ErrNotFound", err)
	}
	if _, err := svc.PreviewSession(ctx, "", "pod-1"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("empty PreviewSession = %v, want ErrNotFound", err)
	}
	if _, err := svc.RecordPreviewFirstOpen(ctx, "", work.Actor{Kind: work.ActorUser, ID: "alice"}); !errors.Is(err, work.ErrInvalid) {
		t.Errorf("empty RecordPreviewFirstOpen = %v, want ErrInvalid", err)
	}
}

func TestPreviewAuthLifecycle(t *testing.T) {
	svc := newPreviewService(t, map[string]string{
		"o/web": `
gate = "make check"

[preview]
command = "make preview"
port = 3000
`,
	})
	ctx := context.Background()
	res, err := svc.Upsert(ctx, work.NewItem{
		Title: "preview auth",
		Repos: []string{"o/web"},
	}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := res.Item.ID
	previewClaim, previewWorkerID := advanceToPreview(t, svc, itemID, "o/web")

	p, err := svc.ReportPreview(ctx, previewClaim.Step.ID, previewWorkerID, work.PreviewReportInput{
		Port:      3000,
		Branch:    "factory/preview-auth",
		CommitSHA: "deadbeef",
		State:     work.PreviewReady,
	}, "previews.example.dev")
	if err != nil {
		t.Fatalf("ReportPreview: %v", err)
	}

	target, err := svc.PreviewTargetByPod(ctx, p.PodName)
	if err != nil {
		t.Fatalf("PreviewTargetByPod: %v", err)
	}
	if target.ID != p.ID || target.PodIP == "" || target.Port != 3000 {
		t.Fatalf("PreviewTargetByPod = %+v, want id %s with non-empty PodIP and port 3000", target, p.ID)
	}
	if _, err := svc.PreviewTargetByPod(ctx, "unknown-pod"); !errors.Is(err, work.ErrNotFound) {
		t.Fatalf("unknown pod = %v, want ErrNotFound", err)
	}

	latest, err := svc.LatestActivePreview(ctx, itemID, "o/web")
	if err != nil || latest.ID != p.ID {
		t.Fatalf("LatestActivePreview = %+v, %v; want %s", latest, err, p.ID)
	}

	// Single-use auth code works once and fails on reuse.
	code, err := svc.CreatePreviewAuthCode(ctx, work.NewPreviewAuthCode{
		PodName:    p.PodName,
		WorkItemID: itemID,
		Subject:    "sub-alice",
		Name:       "alice@example.com",
		Scopes:     auth.Viewer.Scopes(),
		ReturnTo:   "/dashboard?tab=1",
	}, time.Minute)
	if err != nil {
		t.Fatalf("CreatePreviewAuthCode: %v", err)
	}
	taken, err := svc.TakePreviewAuthCode(ctx, code)
	if err != nil {
		t.Fatalf("TakePreviewAuthCode: %v", err)
	}
	if taken.PodName != p.PodName || taken.Name != "alice@example.com" || taken.ReturnTo != "/dashboard?tab=1" {
		t.Errorf("taken = %+v", taken)
	}
	if _, err := svc.TakePreviewAuthCode(ctx, code); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("reused auth code = %v, want ErrNotFound", err)
	}

	// Preview session is bound to its pod and cleared when the preview stops.
	sessCookie, err := svc.CreatePreviewSession(ctx, work.NewPreviewSession{
		PodName:    p.PodName,
		WorkItemID: itemID,
		Subject:    "sub-alice",
		Name:       "alice@example.com",
		Scopes:     auth.Viewer.Scopes(),
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreatePreviewSession: %v", err)
	}
	info, err := svc.PreviewSession(ctx, sessCookie, p.PodName)
	if err != nil || info.Name != "alice@example.com" {
		t.Fatalf("PreviewSession = %+v, %v", info, err)
	}
	if _, err := svc.PreviewSession(ctx, sessCookie, "other-pod"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("PreviewSession for other pod = %v, want ErrNotFound", err)
	}

	// First open is recorded once and emits preview_opened.
	opened, err := svc.RecordPreviewFirstOpen(ctx, p.ID, work.Actor{Kind: work.ActorUser, ID: "alice@example.com"})
	if err != nil || !opened {
		t.Fatalf("first RecordPreviewFirstOpen = %v, %v; want true", opened, err)
	}
	openedAgain, err := svc.RecordPreviewFirstOpen(ctx, p.ID, work.Actor{Kind: work.ActorUser, ID: "bob@example.com"})
	if err != nil || openedAgain {
		t.Fatalf("second RecordPreviewFirstOpen = %v, %v; want false", openedAgain, err)
	}

	// Stopping the preview immediately invalidates its preview sessions.
	if _, err := svc.StopPreview(ctx, itemID, "o/web", "user_stopped", work.Actor{Kind: work.ActorUser, ID: "alice"}); err != nil {
		t.Fatalf("StopPreview: %v", err)
	}
	if _, err := svc.PreviewSession(ctx, sessCookie, p.PodName); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("PreviewSession after StopPreview = %v, want ErrNotFound", err)
	}
	if _, err := svc.LatestActivePreview(ctx, itemID, "o/web"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("LatestActivePreview after StopPreview = %v, want ErrNotFound", err)
	}
}
