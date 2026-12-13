package work

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db"
)

const (
	// PreviewAuthCodeTTL is how long a single-use preview callback code lives.
	PreviewAuthCodeTTL = 60 * time.Second
	// PreviewSessionTTL is how long a host-scoped preview cookie session lives.
	PreviewSessionTTL = time.Hour
)

// ErrPreviewSessionExpired is a preview session past its expiry.
var ErrPreviewSessionExpired = errors.New("this preview session has expired")

// PreviewTarget is the server-side routing target for a preview pod, used
// only by the preview reverse proxy. PodIP is never serialized on public API
// endpoints.
type PreviewTarget struct {
	Preview
	PodIP string
}

// PreviewTargetByPod looks up a preview strictly by its recorded pod name.
// Unknown pods return ErrNotFound.
func (s *Service) PreviewTargetByPod(ctx context.Context, podName string) (PreviewTarget, error) {
	if podName == "" {
		return PreviewTarget{}, fmt.Errorf("preview: %w", ErrNotFound)
	}
	row, err := db.New(s.pool).GetPreviewByPod(ctx, podName)
	if err != nil {
		return PreviewTarget{}, notFound(err, "preview "+podName)
	}
	return PreviewTarget{Preview: previewFromDB(row), PodIP: row.PodIp}, nil
}

// LatestActivePreview returns the newest starting or ready preview for
// (itemID, repo), or ErrNotFound if none is active.
func (s *Service) LatestActivePreview(ctx context.Context, itemID, repo string) (Preview, error) {
	if itemID == "" || repo == "" {
		return Preview{}, fmt.Errorf("active preview: %w", ErrNotFound)
	}
	row, err := db.New(s.pool).LatestActivePreviewForItemRepo(ctx, db.LatestActivePreviewForItemRepoParams{
		WorkItemID: itemID,
		Repo:       repo,
	})
	if err != nil {
		return Preview{}, notFound(err, "active preview for "+repo)
	}
	return previewFromDB(row), nil
}

// NewPreviewAuthCode describes a single-use auth code minted on the main
// factory origin and exchanged on a preview host's callback.
type NewPreviewAuthCode struct {
	PodName    string
	WorkItemID string
	Subject    string
	Name       string
	Scopes     []auth.Scope
	ReturnTo   string
}

func (in NewPreviewAuthCode) validate() error {
	if in.PodName == "" || in.WorkItemID == "" || in.Subject == "" || in.Name == "" || len(in.Scopes) == 0 {
		return fmt.Errorf("%w: preview auth code needs pod_name, work_item_id, subject, name, and scopes", ErrInvalid)
	}
	return nil
}

// PreviewAuthCode is the consumed single-use auth code returned by
// TakePreviewAuthCode.
type PreviewAuthCode struct {
	PodName    string
	WorkItemID string
	Subject    string
	Name       string
	Scopes     []auth.Scope
	ReturnTo   string
}

// CreatePreviewAuthCode stores a single-use preview auth code (hashed with
// SHA-256) valid for ttl (defaulting to PreviewAuthCodeTTL) and returns the
// plaintext code once.
func (s *Service) CreatePreviewAuthCode(ctx context.Context, in NewPreviewAuthCode, ttl time.Duration) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = PreviewAuthCodeTTL
	}
	code := rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(code))
	scopes := scopesToStrings(in.Scopes)
	returnTo := in.ReturnTo
	if returnTo == "" {
		returnTo = "/"
	}
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := q.DeleteExpiredPreviewAuthCodes(ctx); err != nil {
			return fmt.Errorf("drop expired preview auth codes: %w", err)
		}
		if err := q.CreatePreviewAuthCode(ctx, db.CreatePreviewAuthCodeParams{
			CodeHash:   hash[:],
			PodName:    in.PodName,
			WorkItemID: in.WorkItemID,
			Subject:    in.Subject,
			Name:       in.Name,
			Scopes:     scopes,
			ReturnTo:   returnTo,
			TtlSeconds: ttl.Seconds(),
		}); err != nil {
			return fmt.Errorf("create preview auth code: %w", err)
		}
		return nil
	})
	return code, err
}

// TakePreviewAuthCode atomically deletes and returns the auth code matching
// code. Unknown, already-used, or expired codes return ErrNotFound.
func (s *Service) TakePreviewAuthCode(ctx context.Context, code string) (PreviewAuthCode, error) {
	if code == "" {
		return PreviewAuthCode{}, fmt.Errorf("preview auth code: %w", ErrNotFound)
	}
	hash := sha256.Sum256([]byte(code))
	row, err := db.New(s.pool).TakePreviewAuthCode(ctx, hash[:])
	if err == nil && !row.Live {
		err = fmt.Errorf("expired: %w", ErrNotFound)
	}
	if err != nil {
		return PreviewAuthCode{}, notFound(err, "preview auth code")
	}
	return PreviewAuthCode{
		PodName:    row.PodName,
		WorkItemID: row.WorkItemID,
		Subject:    row.Subject,
		Name:       row.Name,
		Scopes:     stringsToScopes(row.Scopes),
		ReturnTo:   row.ReturnTo,
	}, nil
}

// NewPreviewSession describes a host-scoped preview session for one pod.
type NewPreviewSession struct {
	PodName    string
	WorkItemID string
	Subject    string
	Name       string
	Scopes     []auth.Scope
}

func (in NewPreviewSession) validate() error {
	if in.PodName == "" || in.WorkItemID == "" || in.Subject == "" || in.Name == "" || len(in.Scopes) == 0 {
		return fmt.Errorf("%w: preview session needs pod_name, work_item_id, subject, name, and scopes", ErrInvalid)
	}
	return nil
}

// PreviewSessionInfo is a verified preview session.
type PreviewSessionInfo struct {
	PodName    string
	WorkItemID string
	Subject    string
	Name       string
	Scopes     []auth.Scope
	ExpiresAt  time.Time
}

// CreatePreviewSession creates a preview session bound to in.PodName valid for
// ttl (defaulting to PreviewSessionTTL), stores its SHA-256 hash, and returns
// the plaintext cookie value once.
func (s *Service) CreatePreviewSession(ctx context.Context, in NewPreviewSession, ttl time.Duration) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = PreviewSessionTTL
	}
	raw := rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(raw))
	scopes := scopesToStrings(in.Scopes)
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := q.DeleteExpiredPreviewSessions(ctx); err != nil {
			return fmt.Errorf("drop expired preview sessions: %w", err)
		}
		if _, err := q.CreatePreviewSession(ctx, db.CreatePreviewSessionParams{
			SessionHash: hash[:],
			PodName:     in.PodName,
			WorkItemID:  in.WorkItemID,
			Subject:     in.Subject,
			Name:        in.Name,
			Scopes:      scopes,
			TtlSeconds:  ttl.Seconds(),
		}); err != nil {
			return fmt.Errorf("create preview session: %w", err)
		}
		return nil
	})
	return raw, err
}

// PreviewSession verifies a preview cookie value against podName and expiry.
// Unknown sessions or pod mismatches return ErrNotFound; expired sessions
// return ErrPreviewSessionExpired.
func (s *Service) PreviewSession(ctx context.Context, raw, podName string) (PreviewSessionInfo, error) {
	if raw == "" || podName == "" {
		return PreviewSessionInfo{}, fmt.Errorf("preview session: %w", ErrNotFound)
	}
	hash := sha256.Sum256([]byte(raw))
	row, err := db.New(s.pool).GetPreviewSession(ctx, hash[:])
	if err != nil {
		return PreviewSessionInfo{}, notFound(err, "preview session")
	}
	if row.PodName != podName {
		return PreviewSessionInfo{}, fmt.Errorf("preview session: %w", ErrNotFound)
	}
	if !time.Now().Before(row.ExpiresAt) {
		return PreviewSessionInfo{}, ErrPreviewSessionExpired
	}
	return PreviewSessionInfo{
		PodName:    row.PodName,
		WorkItemID: row.WorkItemID,
		Subject:    row.Subject,
		Name:       row.Name,
		Scopes:     stringsToScopes(row.Scopes),
		ExpiresAt:  row.ExpiresAt,
	}, nil
}

// RecordPreviewFirstOpen atomically records the first time a preview is opened
// (WHERE first_opened_at IS NULL) and writes a preview_opened event. It returns
// true only on the first open.
func (s *Service) RecordPreviewFirstOpen(ctx context.Context, previewID string, actor Actor) (bool, error) {
	if previewID == "" {
		return false, fmt.Errorf("%w: preview id is required", ErrInvalid)
	}
	opened := false
	err := s.inTx(ctx, func(q *db.Queries) error {
		n, err := q.RecordPreviewFirstOpen(ctx, db.RecordPreviewFirstOpenParams{
			ID:    previewID,
			Actor: actor.ID,
		})
		if err != nil {
			return fmt.Errorf("record preview first open: %w", err)
		}
		if n == 0 {
			return nil
		}
		row, err := q.GetPreviewByID(ctx, previewID)
		if err != nil {
			return notFound(err, "preview "+previewID)
		}
		if _, err := writeEvent(ctx, q, row.WorkItemID, actor, EventPreviewOpened, "", "", map[string]any{
			"preview_id": row.ID,
			"step_id":    row.StepID,
			"repo":       row.Repo,
			"pod_name":   row.PodName,
			"url":        row.Url,
		}); err != nil {
			return err
		}
		opened = true
		return nil
	})
	return opened, err
}

func scopesToStrings(scopes []auth.Scope) []string {
	out := make([]string, len(scopes))
	for i, sc := range scopes {
		out[i] = string(sc)
	}
	return out
}

func stringsToScopes(scopes []string) []auth.Scope {
	out := make([]auth.Scope, len(scopes))
	for i, sc := range scopes {
		out[i] = auth.Scope(sc)
	}
	return out
}
