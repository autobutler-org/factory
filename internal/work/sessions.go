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

// SignInTTL is how long a sign-in may take between leaving for the issuer
// and coming back.
const SignInTTL = 10 * time.Minute

// ErrSessionExpired is a session past its expiry.
var ErrSessionExpired = errors.New("this sign-in session has expired")

// PendingSignIn is an OIDC authorization request in flight.
type PendingSignIn struct {
	State, Nonce, Verifier string
	// ReturnTo is the UI path to go back to.
	ReturnTo string
}

// StartSignIn keeps a sign-in in flight for SignInTTL, under its state's
// SHA-256, and drops the ones that expired.
func (s *Service) StartSignIn(ctx context.Context, in PendingSignIn) error {
	hash := sha256.Sum256([]byte(in.State))
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := q.DeleteExpiredSignIns(ctx); err != nil {
			return fmt.Errorf("drop expired sign-ins: %w", err)
		}
		err := q.StartSignIn(ctx, db.StartSignInParams{
			StateHash: hash[:], Nonce: in.Nonce, Verifier: in.Verifier, ReturnTo: in.ReturnTo, TtlSeconds: SignInTTL.Seconds(),
		})
		if err != nil {
			return fmt.Errorf("start a sign-in: %w", err)
		}
		return nil
	})
}

// TakeSignIn returns the sign-in in flight with this state and deletes it,
// so a state works once. An unknown, used or expired state is ErrNotFound.
func (s *Service) TakeSignIn(ctx context.Context, state string) (PendingSignIn, error) {
	hash := sha256.Sum256([]byte(state))
	row, err := db.New(s.pool).TakeSignIn(ctx, hash[:])
	if err == nil && !row.Live {
		err = fmt.Errorf("expired: %w", ErrNotFound)
	}
	if err != nil {
		return PendingSignIn{}, notFound(err, "sign-in")
	}
	return PendingSignIn{State: state, Nonce: row.Nonce, Verifier: row.Verifier, ReturnTo: row.ReturnTo}, nil
}

// NewSession is a person who signed in.
type NewSession struct {
	Subject, Name string
	Scopes        []auth.Scope
}

// CreateSession starts a session that lasts ttl and returns its ID, which
// is returned only here and stored only as its SHA-256. It drops the
// sessions that expired.
func (s *Service) CreateSession(ctx context.Context, in NewSession, ttl time.Duration) (string, error) {
	if in.Subject == "" || in.Name == "" || len(in.Scopes) == 0 {
		return "", fmt.Errorf("%w: a session needs a subject, a name and scopes", ErrInvalid)
	}
	id := rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(id))
	scopes := make([]string, len(in.Scopes))
	for i, sc := range in.Scopes {
		scopes[i] = string(sc)
	}
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := q.DeleteExpiredSessions(ctx); err != nil {
			return fmt.Errorf("drop expired sessions: %w", err)
		}
		if _, err := q.CreateSession(ctx, db.CreateSessionParams{
			IDHash: hash[:], Subject: in.Subject, Name: in.Name, Scopes: scopes, TtlSeconds: ttl.Seconds(),
		}); err != nil {
			return fmt.Errorf("create a session: %w", err)
		}
		return nil
	})
	return id, err
}

// SessionPrincipal returns the person a session ID belongs to, named as
// they signed in. An unknown or ended session is ErrNotFound; one past its
// expiry, ErrSessionExpired.
func (s *Service) SessionPrincipal(ctx context.Context, id string) (auth.Principal, error) {
	p, _, err := s.SessionInfo(ctx, id)
	return p, err
}

// SessionInfo returns the principal and OIDC subject a session ID belongs to.
// An unknown or ended session is ErrNotFound; one past its expiry,
// ErrSessionExpired.
func (s *Service) SessionInfo(ctx context.Context, id string) (auth.Principal, string, error) {
	hash := sha256.Sum256([]byte(id))
	row, err := db.New(s.pool).SessionByHash(ctx, hash[:])
	if err != nil {
		return auth.Principal{}, "", notFound(err, "session")
	}
	if !time.Now().Before(row.ExpiresAt) {
		return auth.Principal{}, "", ErrSessionExpired
	}
	scopes := make([]auth.Scope, len(row.Scopes))
	for i, sc := range row.Scopes {
		scopes[i] = auth.Scope(sc)
	}
	return auth.Principal{Name: row.Name, Scopes: scopes}, row.Subject, nil
}

// EndSession signs a session out. Ending an unknown one is not an error.
func (s *Service) EndSession(ctx context.Context, id string) error {
	hash := sha256.Sum256([]byte(id))
	if err := db.New(s.pool).DeleteSession(ctx, hash[:]); err != nil {
		return fmt.Errorf("end the session: %w", err)
	}
	return nil
}
