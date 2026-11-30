// Package signin signs people in with OpenID Connect. For the server: the
// authorization code flow with PKCE, state and nonce, the ID token verified
// against the issuer's keys (signature, issuer, audience, expiry, nonce) by
// go-oidc, the person's role taken from the groups claim, and Bearer, which
// verifies an ID token `factory login` obtained for the CLI's client and
// maps it to the same person and role. It also has the Limiter the sign-in
// routes use. For the CLI (device.go): the device authorization flow, the
// refresh of an expired ID token, and the 0600 file the sign-in is kept in.
// It knows no provider by name: everything comes from the issuer's
// discovery document. The server side keeps nothing between requests and
// holds no SQL and no HTTP handlers: internal/work stores attempts and
// sessions, and internal/api serves /auth/*.
package signin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// GroupsClaim is the ID token claim the person's groups are read from.
const GroupsClaim = "groups"

// httpTimeout bounds each call to the issuer.
const httpTimeout = 10 * time.Second

// Errors Finish returns.
var (
	// ErrRefused is an ID token or code exchange the server does not
	// accept: expired, another issuer or audience, a bad signature, a
	// nonce or PKCE verifier that does not match, or no subject.
	ErrRefused = errors.New("sign-in refused")
	// ErrNoRole is a person in no group mapped to a role.
	ErrNoRole = errors.New("signed in, but in no group that has a factory role")
)

// Config is the OIDC client.
type Config struct {
	// Issuer is the issuer URL; the rest is discovered from it.
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is the server's /auth/callback as the browser reaches it.
	RedirectURL string
	// Roles maps a group in the groups claim to a role. A person in several
	// gets the highest.
	Roles map[string]auth.Role
	// CLIClientID is the public client `factory login` signs in with by the
	// device flow. Empty turns CLI sign-in off.
	CLIClientID string
}

// Provider is a configured OIDC client.
type Provider struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	roles    map[string]auth.Role
	client   *http.Client
	// cli verifies the CLI's ID tokens; nil when CLI sign-in is off.
	cli       *oidc.IDTokenVerifier
	cliClient CLIClient
}

// New reads the issuer's discovery document and returns the Provider.
func New(ctx context.Context, cfg Config) (*Provider, error) {
	if len(cfg.Roles) == 0 {
		return nil, errors.New("no group is mapped to a role, so nobody could sign in")
	}
	client := &http.Client{Timeout: httpTimeout}
	// The key set keeps this context to fetch keys later, so it carries the
	// client and is never canceled.
	ctx = oidc.ClientContext(context.WithoutCancel(ctx), client)
	discover, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	op, err := oidc.NewProvider(discover, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("read the OIDC discovery document of %s: %w", cfg.Issuer, err)
	}
	p := &Provider{
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL,
			Endpoint: op.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email", "profile"},
		},
		verifier: op.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		roles:    cfg.Roles,
		client:   client,
	}
	if cfg.CLIClientID != "" {
		p.cli = op.Verifier(&oidc.Config{ClientID: cfg.CLIClientID})
		p.cliClient = CLIClient{Issuer: cfg.Issuer, ClientID: cfg.CLIClientID}
	}
	return p, nil
}

// CLI is the issuer and client `factory login` signs in with, and false
// when CLI sign-in is off.
func (p *Provider) CLI() (CLIClient, bool) { return p.cliClient, p.cli != nil }

// Bearer verifies an ID token the CLI's client obtained by the device flow
// and sent as a bearer token: signature, issuer, audience (the CLI's client)
// and expiry, then the same subject and role checks as a browser sign-in.
func (p *Provider) Bearer(ctx context.Context, raw string) (Person, error) {
	if p.cli == nil {
		return Person{}, fmt.Errorf("%w: this server has no CLI client (--oidc-cli-client-id)", ErrRefused)
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.client), httpTimeout)
	defer cancel()
	id, err := p.cli.Verify(ctx, raw)
	if err != nil {
		return Person{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	return p.person(id)
}

// Attempt is one sign-in in flight: what the callback must match.
type Attempt struct {
	State, Nonce, Verifier string
}

// Start begins a sign-in: a fresh state, nonce and PKCE verifier, and the
// issuer URL to send the browser to.
func (p *Provider) Start() (Attempt, string) {
	a := Attempt{State: rand.Text() + rand.Text(), Nonce: rand.Text() + rand.Text(), Verifier: oauth2.GenerateVerifier()}
	return a, p.oauth.AuthCodeURL(a.State, oidc.Nonce(a.Nonce), oauth2.S256ChallengeOption(a.Verifier))
}

// Person is who signed in.
type Person struct {
	// Subject is the issuer's stable ID for the person.
	Subject string
	// Name is what events record: the email, or the subject without one.
	Name string
	Role auth.Role
}

// Finish exchanges the code from the callback of attempt a and verifies the
// ID token it returns. The caller has already matched the callback's state
// to a.
func (p *Provider) Finish(ctx context.Context, code string, a Attempt) (Person, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.client), httpTimeout)
	defer cancel()
	tok, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(a.Verifier))
	if err != nil {
		return Person{}, fmt.Errorf("%w: the issuer refused the code: %w", ErrRefused, err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Person{}, fmt.Errorf("%w: the issuer returned no ID token", ErrRefused)
	}
	id, err := p.verifier.Verify(ctx, raw)
	if err != nil {
		return Person{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(a.Nonce)) != 1 {
		return Person{}, fmt.Errorf("%w: the ID token's nonce is not this sign-in's", ErrRefused)
	}
	return p.person(id)
}

// person is who a verified ID token names, and their role.
func (p *Provider) person(id *oidc.IDToken) (Person, error) {
	if id.Subject == "" {
		return Person{}, fmt.Errorf("%w: the ID token names no subject", ErrRefused)
	}
	var claims struct {
		Email  string   `json:"email"`
		Groups []string `json:"groups"`
	}
	if err := id.Claims(&claims); err != nil {
		return Person{}, fmt.Errorf("%w: read the ID token's claims: %w", ErrRefused, err)
	}
	role, ok := p.role(claims.Groups)
	if !ok {
		return Person{}, fmt.Errorf("%w (%s claim: %s)", ErrNoRole, GroupsClaim, strings.Join(claims.Groups, ", "))
	}
	name := claims.Email
	if name == "" {
		name = id.Subject
	}
	return Person{Subject: id.Subject, Name: name, Role: role}, nil
}

// role is the highest role any of groups maps to.
func (p *Provider) role(groups []string) (auth.Role, bool) {
	best := -1
	for _, g := range groups {
		if r, ok := p.roles[g]; ok {
			best = max(best, slices.Index(auth.Roles(), r))
		}
	}
	if best < 0 {
		return "", false
	}
	return auth.Roles()[best], true
}

// ParseRoles reads group=role pairs, comma-separated, such as
// "factory-admins=admin,factory-devs=operator".
func ParseRoles(s string) (map[string]auth.Role, error) {
	out := map[string]auth.Role{}
	for pair := range strings.SplitSeq(s, ",") {
		group, role, ok := strings.Cut(strings.TrimSpace(pair), "=")
		group, role = strings.TrimSpace(group), strings.TrimSpace(role)
		switch {
		case pair == "" && s == "":
			return nil, errors.New("no group=role pair; give at least one, such as factory-admins=admin")
		case !ok || group == "":
			return nil, fmt.Errorf("%q is not group=role, such as factory-admins=admin", pair)
		case auth.Role(role).Scopes() == nil:
			return nil, fmt.Errorf("%q: role %q does not exist; use viewer, operator or admin", pair, role)
		case out[group] != "":
			return nil, fmt.Errorf("group %q is mapped twice", group)
		}
		out[group] = auth.Role(role)
	}
	return out, nil
}

// Limiter caps attempts per key (a client address) per minute, in a fixed
// window that starts at the first attempt after the last window ended. It
// has the shape of the webhook limiter in #99 (internal/adapters), copied
// rather than shared while that is unmerged.
//
// ponytail: in memory, so each replica has its own budget; a shared store
// if replicas multiply.
type Limiter struct {
	limit int

	mu      sync.Mutex
	windows map[string]window
}

type window struct {
	start time.Time
	used  int
}

// maxKeys is when Allow drops the windows that have ended, so a flood of
// addresses cannot grow the map without bound.
const maxKeys = 10000

// NewLimiter returns a Limiter that lets perMinute attempts a minute through
// for each key.
func NewLimiter(perMinute int) *Limiter {
	return &Limiter{limit: perMinute, windows: map[string]window{}}
}

// Allow reports whether another attempt from key fits in its minute at now,
// and counts it when it does.
func (l *Limiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.windows) >= maxKeys {
		for k, w := range l.windows {
			if now.Sub(w.start) >= time.Minute {
				delete(l.windows, k)
			}
		}
	}
	w := l.windows[key]
	if w.start.IsZero() || now.Sub(w.start) >= time.Minute {
		w = window{start: now}
	}
	if w.used >= l.limit {
		return false
	}
	w.used++
	l.windows[key] = w
	return true
}
