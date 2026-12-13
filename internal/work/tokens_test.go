package work_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/work"
)

func TestCreateTokenStoresOnlyItsHash(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	tok, secret, err := svc.CreateToken(ctx, work.TokenInput{Name: "deploy-bot", Scopes: []auth.Scope{auth.ScopeEnqueue}, CreatedBy: "shared-token"})
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if !strings.HasPrefix(secret, work.TokenPrefix) || len(secret) != len(work.TokenPrefix)+52 {
		t.Errorf("token = %q, want %s and 52 random characters", secret, work.TokenPrefix)
	}
	if tok.Name != "deploy-bot" || !slices.Equal(tok.Scopes, []string{"work:enqueue"}) || tok.CreatedBy != "shared-token" {
		t.Errorf("token row = %+v", tok)
	}
	if tok.Sources == nil || len(tok.Sources) != 0 || tok.Repos == nil || len(tok.Repos) != 0 {
		t.Errorf("unrestricted limits = sources %#v, repos %#v; want non-nil empty slices", tok.Sources, tok.Repos)
	}
	var stored []byte
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM api_tokens WHERE name = 'deploy-bot'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256([]byte(secret)); !slices.Equal(stored, want[:]) {
		t.Errorf("stored %x, want the token's SHA-256", stored)
	}

	p, err := svc.TokenPrincipal(ctx, secret)
	if err != nil {
		t.Fatalf("TokenPrincipal: %v", err)
	}
	if p.Name != "token:deploy-bot" || !p.Allows(auth.ScopeEnqueue) || p.Allows(auth.ScopeRead) {
		t.Errorf("principal = %+v, want token:deploy-bot with work:enqueue only", p)
	}
}

func TestCreateTokenRefuses(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	read := []auth.Scope{auth.ScopeRead}
	if _, _, err := svc.CreateToken(ctx, work.TokenInput{Name: "taken", Scopes: read, CreatedBy: "a"}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	tests := []struct {
		name string
		in   work.TokenInput
	}{
		{"bad name", work.TokenInput{Name: "Has Spaces", Scopes: read, CreatedBy: "a"}},
		{"empty name", work.TokenInput{Name: "", Scopes: read, CreatedBy: "a"}},
		{"name taken", work.TokenInput{Name: "taken", Scopes: read, CreatedBy: "a"}},
		{"no scopes", work.TokenInput{Name: "n1", CreatedBy: "a"}},
		{"unknown scope", work.TokenInput{Name: "n2", Scopes: []auth.Scope{"root"}, CreatedBy: "a"}},
		{"expired already", work.TokenInput{Name: "n3", Scopes: read, CreatedBy: "a", ExpiresAt: &past}},
		{"no creator", work.TokenInput{Name: "n4", Scopes: read}},
		{"empty source", work.TokenInput{Name: "n5", Scopes: read, CreatedBy: "a", Sources: []string{"github", ""}}},
		{"whitespace source", work.TokenInput{Name: "n6", Scopes: read, CreatedBy: "a", Sources: []string{"   "}}},
		{"repo without slash", work.TokenInput{Name: "n7", Scopes: read, CreatedBy: "a", Repos: []string{"factory"}}},
		{"repo empty owner", work.TokenInput{Name: "n8", Scopes: read, CreatedBy: "a", Repos: []string{"/factory"}}},
		{"repo empty name", work.TokenInput{Name: "n9", Scopes: read, CreatedBy: "a", Repos: []string{"autobutler-org/"}}},
		{"repo extra slash", work.TokenInput{Name: "n10", Scopes: read, CreatedBy: "a", Repos: []string{"a/b/c"}}},
		{"repo internal whitespace", work.TokenInput{Name: "n11", Scopes: read, CreatedBy: "a", Repos: []string{"autobutler-org/my repo"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := svc.CreateToken(ctx, tt.in); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("CreateToken = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestTokenPrincipalRefuses(t *testing.T) {
	ctx := context.Background()
	svc, pool := newService(t)
	read := []auth.Scope{auth.ScopeRead}
	_, revoked, err := svc.CreateToken(ctx, work.TokenInput{Name: "revoked", Scopes: read, CreatedBy: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RevokeToken(ctx, "revoked"); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(time.Hour)
	_, expired, err := svc.CreateToken(ctx, work.TokenInput{Name: "expired", Scopes: read, CreatedBy: "a", ExpiresAt: &soon})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at = now() - interval '1 second' WHERE name = 'expired'`); err != nil {
		t.Fatal(err)
	}
	unknown := work.TokenPrefix + strings.Repeat("A", 52)
	tests := []struct {
		name, token string
		want        error
	}{
		{"revoked", revoked, work.ErrTokenRevoked},
		{"expired", expired, work.ErrTokenExpired},
		{"unknown", unknown, work.ErrNotFound},
		{"too short", work.TokenPrefix + "AAAA", work.ErrTokenMalformed},
		{"not base32", work.TokenPrefix + strings.Repeat("a", 52), work.ErrTokenMalformed},
		{"wrong prefix", "xyz_" + strings.Repeat("A", 52), work.ErrTokenMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if p, err := svc.TokenPrincipal(ctx, tt.token); !errors.Is(err, tt.want) {
				t.Errorf("TokenPrincipal = %+v, %v; want %v", p, err, tt.want)
			}
		})
	}
}

func TestRevokeToken(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	if _, _, err := svc.CreateToken(ctx, work.TokenInput{Name: "t", Scopes: []auth.Scope{auth.ScopeRead}, CreatedBy: "a"}); err != nil {
		t.Fatal(err)
	}
	first, err := svc.RevokeToken(ctx, "t")
	if err != nil || first.RevokedAt == nil {
		t.Fatalf("RevokeToken = %+v, %v", first, err)
	}
	again, err := svc.RevokeToken(ctx, "t")
	if err != nil || !again.RevokedAt.Equal(*first.RevokedAt) {
		t.Errorf("revoking again = %+v, %v; want the first revocation kept", again, err)
	}
	if _, err := svc.RevokeToken(ctx, "missing"); !errors.Is(err, work.ErrNotFound) {
		t.Errorf("revoking an unknown token = %v, want ErrNotFound", err)
	}
	list, err := svc.Tokens(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "t" {
		t.Errorf("Tokens = %+v, %v", list, err)
	}
}

func TestCreateTokenWithLimits(t *testing.T) {
	ctx := context.Background()
	svc, _ := newService(t)
	tok, secret, err := svc.CreateToken(ctx, work.TokenInput{
		Name:      "scoped-bot",
		Scopes:    []auth.Scope{auth.ScopeEnqueue, auth.ScopeWrite},
		Sources:   []string{" jira ", "github", "jira"},
		Repos:     []string{" autobutler-org/quark ", "Autobutler-Org/Quark", "autobutler-org/factory"},
		CreatedBy: "shared-token",
	})
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	wantSources := []string{"github", "jira"}
	wantRepos := []string{"autobutler-org/factory", "Autobutler-Org/Quark"}
	if !slices.Equal(tok.Sources, wantSources) {
		t.Errorf("tok.Sources = %v, want %v", tok.Sources, wantSources)
	}
	if !slices.Equal(tok.Repos, wantRepos) {
		t.Errorf("tok.Repos = %v, want %v", tok.Repos, wantRepos)
	}

	p, err := svc.TokenPrincipal(ctx, secret)
	if err != nil {
		t.Fatalf("TokenPrincipal: %v", err)
	}
	if !slices.Equal(p.Sources, wantSources) || !slices.Equal(p.Repos, wantRepos) {
		t.Errorf("principal limits = sources %v repos %v, want %v %v", p.Sources, p.Repos, wantSources, wantRepos)
	}
}

func TestCreateTokenValidatesLimitsWithoutDB(t *testing.T) {
	ctx := context.Background()
	svc := work.New(nil)
	read := []auth.Scope{auth.ScopeRead}
	tests := []struct {
		name string
		in   work.TokenInput
	}{
		{"empty source", work.TokenInput{Name: "n1", Scopes: read, CreatedBy: "a", Sources: []string{""}}},
		{"whitespace source", work.TokenInput{Name: "n2", Scopes: read, CreatedBy: "a", Sources: []string{"\t "}}},
		{"repo without slash", work.TokenInput{Name: "n3", Scopes: read, CreatedBy: "a", Repos: []string{"quark"}}},
		{"repo empty owner", work.TokenInput{Name: "n4", Scopes: read, CreatedBy: "a", Repos: []string{"/quark"}}},
		{"repo empty name", work.TokenInput{Name: "n5", Scopes: read, CreatedBy: "a", Repos: []string{"org/"}}},
		{"repo two slashes", work.TokenInput{Name: "n6", Scopes: read, CreatedBy: "a", Repos: []string{"org/a/b"}}},
		{"repo with spaces", work.TokenInput{Name: "n7", Scopes: read, CreatedBy: "a", Repos: []string{"org/a b"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := svc.CreateToken(ctx, tt.in); !errors.Is(err, work.ErrInvalid) {
				t.Errorf("CreateToken = %v, want ErrInvalid", err)
			}
		})
	}
}
