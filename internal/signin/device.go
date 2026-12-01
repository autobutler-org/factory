package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// CLIClient is what `factory login` needs from the server (GET /auth/cli):
// the issuer and the CLI's public client there.
type CLIClient struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
}

// DeviceCode is what a person does to approve a CLI sign-in: open the
// verification URI and enter the user code there before Expiry.
type DeviceCode struct {
	VerificationURI, VerificationURIComplete, UserCode string
	Expiry                                             time.Time
}

// Errors of the device flow and of a stored sign-in.
var (
	ErrDenied       = errors.New("the identity provider denied the sign-in")
	ErrCodeExpired  = errors.New("the sign-in code expired before it was approved")
	ErrNoDeviceFlow = errors.New("the identity provider offers no device authorization endpoint")
	ErrLoginExpired = errors.New("the stored sign-in has expired")
	ErrNoLogin      = errors.New("no stored sign-in")
)

const (
	// maxDeviceWait bounds the wait for approval when the issuer gives the
	// code no expiry.
	maxDeviceWait = 15 * time.Minute
	// refreshBefore is how long before its ID token expires a sign-in is
	// refreshed, so a request does not reach the server with a token that
	// expires on the way.
	refreshBefore = time.Minute
	offlineAccess = "offline_access"
)

// Login is a person's CLI sign-in as it is stored: the server it is for,
// the issuer and client it came from, the ID token the CLI sends as its
// bearer token and when it expires, and the refresh token, when the issuer
// gave one, that gets the next ID token.
type Login struct {
	Server       string    `json:"server"`
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"client_id"`
	Name         string    `json:"name"`
	IDToken      string    `json:"id_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expiry       time.Time `json:"expiry"`
}

// DeviceLogin signs a person in by the device authorization flow (RFC 8628)
// against c: show tells them where to approve it, and DeviceLogin polls the
// issuer until they do, they deny it, the code expires or ctx ends. The
// Login it returns has no Server; the caller sets it.
func DeviceLogin(ctx context.Context, c CLIClient, show func(DeviceCode)) (Login, error) {
	op, conf, ctx, err := discover(ctx, c)
	if err != nil {
		return Login{}, err
	}
	if conf.Endpoint.DeviceAuthURL == "" {
		return Login{}, fmt.Errorf("%w (%s)", ErrNoDeviceFlow, c.Issuer)
	}
	asked, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	da, err := conf.DeviceAuth(asked)
	if err != nil {
		return Login{}, fmt.Errorf("ask %s for a sign-in code: %w", c.Issuer, err)
	}
	if da.Expiry.IsZero() {
		da.Expiry = time.Now().Add(maxDeviceWait)
	}
	show(DeviceCode{VerificationURI: da.VerificationURI, VerificationURIComplete: da.VerificationURIComplete, UserCode: da.UserCode, Expiry: da.Expiry})
	// DeviceAccessToken waits until da.Expiry at most; each poll is bounded
	// by the HTTP client's timeout.
	tok, err := conf.DeviceAccessToken(ctx, da)
	var re *oauth2.RetrieveError
	switch {
	case ctx.Err() != nil:
		return Login{}, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return Login{}, ErrCodeExpired
	case errors.As(err, &re) && re.ErrorCode == "access_denied":
		return Login{}, ErrDenied
	case errors.As(err, &re) && re.ErrorCode == "expired_token":
		return Login{}, ErrCodeExpired
	case err != nil:
		return Login{}, fmt.Errorf("get the sign-in from %s: %w", c.Issuer, err)
	}
	return verified(ctx, op, c, tok)
}

// Fresh returns l, or when its ID token expires within a minute of now, l
// with the next ID token from its refresh token. A sign-in it cannot
// refresh is ErrLoginExpired.
func (l Login) Fresh(ctx context.Context, now time.Time) (Login, error) {
	if now.Add(refreshBefore).Before(l.Expiry) {
		return l, nil
	}
	if l.RefreshToken == "" {
		return Login{}, fmt.Errorf("%w at %s", ErrLoginExpired, l.Expiry.Format(time.RFC3339))
	}
	c := CLIClient{Issuer: l.Issuer, ClientID: l.ClientID}
	op, conf, ctx, err := discover(ctx, c)
	if err != nil {
		return Login{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	tok, err := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: l.RefreshToken}).Token()
	if err != nil {
		return Login{}, fmt.Errorf("%w at %s, and %s refused to refresh it: %w", ErrLoginExpired, l.Expiry.Format(time.RFC3339), l.Issuer, err)
	}
	next, err := verified(ctx, op, c, tok)
	if err != nil {
		return Login{}, fmt.Errorf("%w: the refreshed sign-in: %w", ErrLoginExpired, err)
	}
	next.Server = l.Server
	if next.RefreshToken == "" {
		next.RefreshToken = l.RefreshToken
	}
	return next, nil
}

// discover reads c's issuer and returns it, the OAuth client, and ctx
// carrying the HTTP client every call to the issuer uses.
func discover(ctx context.Context, c CLIClient) (*oidc.Provider, oauth2.Config, context.Context, error) {
	ctx = oidc.ClientContext(ctx, &http.Client{Timeout: httpTimeout})
	bounded, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	op, err := oidc.NewProvider(bounded, c.Issuer)
	if err != nil {
		return nil, oauth2.Config{}, nil, fmt.Errorf("read the OIDC discovery document of %s: %w", c.Issuer, err)
	}
	scopes := []string{oidc.ScopeOpenID, "email", "profile"}
	var supported struct {
		Scopes []string `json:"scopes_supported"`
	}
	if op.Claims(&supported) == nil && slices.Contains(supported.Scopes, offlineAccess) {
		scopes = append(scopes, offlineAccess)
	}
	// A public client has no secret: its client_id goes in the form, and
	// a refused poll is not tried again with another style of client
	// authentication (which would spend the next answer).
	endpoint := op.Endpoint()
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	return op, oauth2.Config{ClientID: c.ClientID, Endpoint: endpoint, Scopes: scopes}, ctx, nil
}

// verified checks the ID token in tok as the server will, so a sign-in the
// server would refuse is never stored.
func verified(ctx context.Context, op *oidc.Provider, c CLIClient, tok *oauth2.Token) (Login, error) {
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Login{}, fmt.Errorf("%s returned no ID token", c.Issuer)
	}
	id, err := op.Verifier(&oidc.Config{ClientID: c.ClientID}).Verify(ctx, raw)
	if err != nil {
		return Login{}, fmt.Errorf("verify the ID token from %s: %w", c.Issuer, err)
	}
	var claims struct {
		Email string `json:"email"`
	}
	_ = id.Claims(&claims)
	name := claims.Email
	if name == "" {
		name = id.Subject
	}
	return Login{Issuer: c.Issuer, ClientID: c.ClientID, Name: name, IDToken: raw, RefreshToken: tok.RefreshToken, Expiry: id.Expiry}, nil
}

// LoginPath is where the CLI keeps its sign-in: login.json in factory's
// directory under the user's config directory.
func LoginPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find the user config directory for the stored sign-in: %w", err)
	}
	return filepath.Join(dir, "factory", "login.json"), nil
}

// LoadLogin reads the sign-in at path: ErrNoLogin when there is none, and
// a refusal when anyone but its owner may read it.
func LoadLogin(path string) (Login, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Login{}, ErrNoLogin
	}
	if err != nil {
		return Login{}, fmt.Errorf("read the stored sign-in: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return Login{}, fmt.Errorf("the stored sign-in %s may be read by others (mode %v): run 'chmod 600 %s', or delete it and run 'factory login'",
			path, info.Mode().Perm(), path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Login{}, fmt.Errorf("read the stored sign-in: %w", err)
	}
	var l Login
	if err := json.Unmarshal(data, &l); err != nil {
		return Login{}, fmt.Errorf("the stored sign-in %s is not valid: %w. Delete it and run 'factory login'", path, err)
	}
	return l, nil
}

// SaveLogin writes l to path, readable by its owner only (0600), replacing
// any sign-in there in one rename.
func SaveLogin(path string, l Login) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the directory for the stored sign-in: %w", err)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	// CreateTemp makes the file 0600.
	f, err := os.CreateTemp(filepath.Dir(path), ".login-*.json")
	if err != nil {
		return fmt.Errorf("store the sign-in: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("store the sign-in: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store the sign-in: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("store the sign-in: %w", err)
	}
	return nil
}
