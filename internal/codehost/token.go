package codehost

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultGitHubAPI is the GitHub REST API base URL.
const DefaultGitHubAPI = "https://api.github.com"

// ErrBadPrivateKey is returned for a GitHub App private key that cannot be
// used. Its message never includes the key.
var ErrBadPrivateKey = errors.New("GitHub App private key is not a PEM-encoded RSA key")

// Token is a short-lived GitHub App installation token for one repository.
type Token struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	// CommitIdentity, when set, is who the worker commits as. The factory
	// server adds it beside the token; GitHub never sends it.
	CommitIdentity *Identity `json:"commit_identity,omitempty"`
}

// Identity is a git author and committer.
type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// TokenMinter mints GitHub App installation tokens.
type TokenMinter struct {
	// AppID is the GitHub App's ID (or client ID), used as the JWT issuer.
	AppID string
	// Key is the GitHub App's private key.
	Key *rsa.PrivateKey
	// API is the GitHub REST API base URL; empty means DefaultGitHubAPI.
	API string
	// Client is the HTTP client to use; nil means http.DefaultClient.
	Client *http.Client
}

// ParsePrivateKey parses a GitHub App private key in PEM form, PKCS#1 or
// PKCS#8.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block found", ErrBadPrivateKey)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadPrivateKey, err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: it is not an RSA key", ErrBadPrivateKey)
	}
	return key, nil
}

// appJWT signs the RS256 JWT that authenticates as the App itself.
func (m TokenMinter) appJWT(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{
		"iss": m.AppID,
		"iat": now.Add(-time.Minute).Unix(), // allow for clock drift, as GitHub advises
		"exp": now.Add(9 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	signing := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, m.Key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign app jwt: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// appCall makes one request authenticated as the App, or unauthenticated
// when jwt is empty, and decodes a reply with status want into out.
func (m TokenMinter) appCall(ctx context.Context, jwt, method, path string, in any, want int, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	api := m.API
	if api == "" {
		api = DefaultGitHubAPI
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(api, "/")+path, body)
	if err != nil {
		return err
	}
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	client := m.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	if resp.StatusCode != want {
		return fmt.Errorf("github %s %s: %s: %s", method, path, resp.Status, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("github %s %s: decode: %w", method, path, err)
	}
	return nil
}

// Mint returns an installation token for repo ("owner/name") alone, limited
// to what a worker needs: push a branch, including workflow files
// (workflows: write), open, retarget, comment on and merge a pull request
// (pull_requests: write), add it to a merge queue (merge_queues: write), list
// check runs, read branch protection before a merge (administration: read),
// and read an Actions job log (actions: read). It asks for nothing on the
// tracker side: this package does not touch it. GitHub expires installation tokens
// after one hour, and each call mints a new one. It looks up the App's
// installation on repo first, so one App installed on several owners works.
func (m TokenMinter) Mint(ctx context.Context, repo string) (Token, error) {
	return m.mint(ctx, repo, map[string]string{
		"contents":       "write",
		"pull_requests":  "write",
		"checks":         "read",
		"administration": "read",
		"actions":        "read",
		"workflows":      "write",
		"merge_queues":   "write",
	})
}

// MintIssueReader returns an installation token for repo that can only read
// its issues: the server's own, for the GitHub input adapter to resolve an
// issue enqueued by reference (#18). It is never given to a worker. The App
// needs the Issues: read permission.
func (m TokenMinter) MintIssueReader(ctx context.Context, repo string) (Token, error) {
	return m.mint(ctx, repo, map[string]string{"issues": "read"})
}

// mint returns an installation token for repo alone with permissions.
func (m TokenMinter) mint(ctx context.Context, repo string, permissions map[string]string) (Token, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return Token{}, fmt.Errorf("repository %q is not owner/name", repo)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	jwt, err := m.appJWT(time.Now())
	if err != nil {
		return Token{}, err
	}
	var installation struct {
		ID int64 `json:"id"`
	}
	if err := m.appCall(ctx, jwt, http.MethodGet, "/repos/"+repo+"/installation", nil, http.StatusOK, &installation); err != nil {
		return Token{}, fmt.Errorf("find the GitHub App installation on %s: %w", repo, err)
	}
	in := map[string]any{"repositories": []string{name}, "permissions": permissions}
	var token Token
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation.ID)
	if err := m.appCall(ctx, jwt, http.MethodPost, path, in, http.StatusCreated, &token); err != nil {
		return Token{}, fmt.Errorf("mint an installation token for %s: %w", repo, err)
	}
	return token, nil
}

// Identity is the App's bot account as a git identity: name "<slug>[bot]"
// and email "<bot user ID>+<slug>[bot]@users.noreply.github.com", the
// address GitHub links to the bot. It reads the slug from GET /app with the
// App JWT and the bot's user ID from its public profile, GET
// /users/<slug>[bot], without auth, since the App JWT is for /app endpoints
// only. The noreply domain is github.com's; a GitHub Enterprise Server's may
// differ, so the caller decides whether to use it there.
func (m TokenMinter) Identity(ctx context.Context) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	jwt, err := m.appJWT(time.Now())
	if err != nil {
		return Identity{}, err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if err := m.appCall(ctx, jwt, http.MethodGet, "/app", nil, http.StatusOK, &app); err != nil {
		return Identity{}, fmt.Errorf("read the GitHub App's slug: %w", err)
	}
	if app.Slug == "" {
		return Identity{}, errors.New("read the GitHub App's slug: GET /app returned none")
	}
	login := app.Slug + "[bot]"
	var user struct {
		ID int64 `json:"id"`
	}
	if err := m.appCall(ctx, "", http.MethodGet, "/users/"+url.PathEscape(login), nil, http.StatusOK, &user); err != nil {
		return Identity{}, fmt.Errorf("read the user ID of %s: %w", login, err)
	}
	if user.ID == 0 {
		return Identity{}, fmt.Errorf("read the user ID of %s: GitHub returned none", login)
	}
	return Identity{Name: login, Email: fmt.Sprintf("%d+%s@users.noreply.github.com", user.ID, login)}, nil
}

// IdentityCache remembers the first identity Lookup returns. A failed lookup
// is not remembered, so the next Get tries again: a GitHub outage at the
// first request costs that request its identity, not the server its start.
type IdentityCache struct {
	Lookup func(context.Context) (Identity, error)

	mu  sync.Mutex
	got *Identity
}

// Get returns the cached identity, looking it up first if there is none.
func (c *IdentityCache) Get(ctx context.Context) (Identity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.got != nil {
		return *c.got, nil
	}
	id, err := c.Lookup(ctx)
	if err != nil {
		return Identity{}, err
	}
	c.got = &id
	return id, nil
}

// Installations returns how many installations the App has. It
// authenticates as the App, so it proves the App ID and private key are
// accepted, without minting a token for any repository.
//
// ponytail: reads the first page (up to 100) only; nothing needs the exact
// count past "at least one".
func (m TokenMinter) Installations(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	jwt, err := m.appJWT(time.Now())
	if err != nil {
		return 0, err
	}
	var installations []struct {
		ID int64 `json:"id"`
	}
	if err := m.appCall(ctx, jwt, http.MethodGet, "/app/installations?per_page=100", nil, http.StatusOK, &installations); err != nil {
		return 0, fmt.Errorf("list the GitHub App's installations: %w", err)
	}
	return len(installations), nil
}

// tokenRefreshMargin is how long before its expiry a token is replaced.
const tokenRefreshMargin = 5 * time.Minute

// RefreshingToken holds one installation token and fetches a new one
// whenever the one held is within five minutes of its expiry, so work that
// runs longer than a token lives keeps working. Its Get fits GitHub.Tokens.
// The zero value with Fetch set is ready to use.
type RefreshingToken struct {
	// Fetch asks the factory for a new token.
	Fetch func(context.Context) (Token, error)

	mu  sync.Mutex
	cur Token
}

// Get returns a token that is not about to expire. A failed refresh returns
// an error and keeps the old token, so the next call tries again.
func (r *RefreshingToken) Get(ctx context.Context) (string, error) {
	token, err := r.Token(ctx)
	return token.Token, err
}

// Token is Get with everything Fetch returned beside the token.
func (r *RefreshingToken) Token(ctx context.Context) (Token, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !stale(r.cur, time.Now()) {
		return r.cur, nil
	}
	token, err := r.Fetch(ctx)
	if err != nil {
		return Token{}, fmt.Errorf("refresh the GitHub token: %w", err)
	}
	r.cur = token
	return token, nil
}

// Current returns the token held now without refreshing it, or "" before the
// first Get. It is the one to revoke when the work ends.
func (r *RefreshingToken) Current() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur.Token
}

// stale reports whether token must be replaced at now: there is none yet,
// or it expires within tokenRefreshMargin. A token without an expiry is
// never stale.
func stale(token Token, now time.Time) bool {
	if token.Token == "" {
		return true
	}
	return !token.ExpiresAt.IsZero() && !now.Before(token.ExpiresAt.Add(-tokenRefreshMargin))
}
