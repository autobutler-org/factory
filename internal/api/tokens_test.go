package api_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

type createdToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Scopes    []string   `json:"scopes"`
	Sources   []string   `json:"sources"`
	Repos     []string   `json:"repos"`
	CreatedBy string     `json:"created_by"`
	ExpiresAt *time.Time `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	Token     string     `json:"token"`
	TokenHash any        `json:"token_hash"`
}

func (c *client) createToken(body string) createdToken {
	c.t.Helper()
	var tok createdToken
	if resp := c.do(http.MethodPost, "/api/v1/tokens", body, &tok); resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create token %s: %d", body, resp.StatusCode)
	}
	return tok
}

func TestTokenLifecycle(t *testing.T) {
	c := newServer(t, nil)
	tok := c.createToken(`{"name":"ci","role":"operator"}`)
	if !strings.HasPrefix(tok.Token, work.TokenPrefix) || tok.CreatedBy != "shared-token" || len(tok.Scopes) != 3 || tok.TokenHash != nil {
		t.Fatalf("created = %+v, want the token once, three scopes, created by the shared token, no hash", tok)
	}

	// The token works, and what it changes is recorded as its own.
	var it enqueued
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/work", `{"title":"x","repos":["o/r"]}`, &it); resp.StatusCode != http.StatusCreated {
		t.Fatalf("enqueue with the token: %d", resp.StatusCode)
	}
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/work/"+it.Item.ID+"/transitions", `{"to":"wont_fix","reason":"test"}`, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("transition with the token: %d", resp.StatusCode)
	}
	var events struct {
		Events []struct {
			Type      string `json:"type"`
			ActorKind string `json:"actor_kind"`
			ActorID   string `json:"actor_id"`
		} `json:"events"`
	}
	c.do(http.MethodGet, "/api/v1/work/"+it.Item.ID+"/events", "", &events)
	if len(events.Events) != 2 {
		t.Fatalf("events = %+v", events.Events)
	}
	for _, e := range events.Events {
		if e.ActorKind != work.ActorUser || e.ActorID != "token:ci" {
			t.Errorf("%s recorded by %s %s, want user token:ci", e.Type, e.ActorKind, e.ActorID)
		}
	}

	// Listing shows it without the secret; revoking stops it at once.
	var list struct {
		Tokens []createdToken `json:"tokens"`
	}
	c.do(http.MethodGet, "/api/v1/tokens", "", &list)
	if len(list.Tokens) != 1 || list.Tokens[0].Name != "ci" || list.Tokens[0].Token != "" || list.Tokens[0].TokenHash != nil {
		t.Errorf("list = %+v, want ci without its token or hash", list.Tokens)
	}
	var revoked createdToken
	if resp := c.do(http.MethodDelete, "/api/v1/tokens/ci", "", &revoked); resp.StatusCode != http.StatusOK || revoked.RevokedAt == nil {
		t.Fatalf("revoke: %d %+v", resp.StatusCode, revoked)
	}
	var e apiError
	if resp := c.as(tok.Token, http.MethodGet, "/api/v1/work", "", &e); resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(e.Error.Message, "revoked") || !strings.Contains(e.Error.Message, "factory tokens create") {
		t.Errorf("a revoked token: %d %+v, want 401 that says it was revoked and how to get another", resp.StatusCode, e.Error)
	}
	if resp := c.do(http.MethodDelete, "/api/v1/tokens/nope", "", &e); resp.StatusCode != http.StatusNotFound {
		t.Errorf("revoke an unknown token: %d, want 404", resp.StatusCode)
	}
}

func TestCreateTokenRefusals(t *testing.T) {
	c := newServer(t, nil)
	c.createToken(`{"name":"taken","role":"viewer"}`)
	tests := []struct{ name, body string }{
		{"unknown role", `{"name":"a","role":"root"}`},
		{"unknown scope", `{"name":"a","scopes":["work:delete"]}`},
		{"role and scopes", `{"name":"a","role":"viewer","scopes":["work:read"]}`},
		{"neither", `{"name":"a"}`},
		{"bad name", `{"name":"A B","role":"viewer"}`},
		{"name taken", `{"name":"taken","role":"viewer"}`},
		{"expired already", `{"name":"a","role":"viewer","expires_at":"2020-01-01T00:00:00Z"}`},
		{"empty source", `{"name":"a","role":"operator","sources":[""]}`},
		{"bad repo", `{"name":"a","role":"operator","repos":["not-owner-slash-name"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e apiError
			if resp := c.do(http.MethodPost, "/api/v1/tokens", tt.body, &e); resp.StatusCode != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d %+v, want 422", tt.body, resp.StatusCode, e.Error)
			}
		})
	}
	var e apiError
	if resp := c.do(http.MethodPost, "/api/v1/tokens", `{"name":"a","role":"viewer","secret":"x"}`, &e); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d, want 400", resp.StatusCode)
	}
}

// TestTokenRefusals: each way a credential is refused says how to get one
// that works, and never echoes what was sent.
func TestTokenRefusals(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	svc := work.New(pool)
	srv := httptest.NewServer(api.New(api.Config{Work: svc, Ready: func(context.Context) error { return nil }, Token: token, Logger: slog.New(slog.DiscardHandler)}))
	t.Cleanup(srv.Close)
	c := &client{t: t, srv: srv}

	read := []auth.Scope{auth.ScopeRead}
	soon := time.Now().Add(time.Hour)
	_, expired, err := svc.CreateToken(ctx, work.TokenInput{Name: "expiring", Scopes: read, CreatedBy: "t", ExpiresAt: &soon})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at = now() - interval '1 second' WHERE name = 'expiring'`); err != nil {
		t.Fatal(err)
	}
	_, revoked, err := svc.CreateToken(ctx, work.TokenInput{Name: "revoked", Scopes: read, CreatedBy: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RevokeToken(ctx, "revoked"); err != nil {
		t.Fatal(err)
	}
	_, viewer, err := svc.CreateToken(ctx, work.TokenInput{Name: "viewer", Scopes: read, CreatedBy: "t"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, bearer, method, path string
		status                     int
		says                       []string
	}{
		{"missing", "", http.MethodGet, "/api/v1/work", 401, []string{"Authorization: Bearer", "factory tokens create"}},
		{"wrong shared token", "s3cretX", http.MethodGet, "/api/v1/work", 401, []string{"factory tokens create"}},
		{"malformed", work.TokenPrefix + "short", http.MethodGet, "/api/v1/work", 401, []string{"not an API token"}},
		{"unknown", work.TokenPrefix + strings.Repeat("A", 52), http.MethodGet, "/api/v1/work", 401, []string{"does not know", "factory tokens create"}},
		{"revoked", revoked, http.MethodGet, "/api/v1/work", 401, []string{"revoked", "factory tokens create"}},
		{"expired", expired, http.MethodGet, "/api/v1/work", 401, []string{"expired", "factory tokens create"}},
		{"wrong role", viewer, http.MethodPost, "/api/v1/work/x/transitions", 403, []string{"work:write", "token:viewer", "factory tokens create"}},
		{"wrong scope", viewer, http.MethodPost, "/api/v1/tokens", 403, []string{"admin", "factory tokens create"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e apiError
			resp := c.as(tt.bearer, tt.method, tt.path, `{}`, &e)
			if resp.StatusCode != tt.status {
				t.Fatalf("%d %+v, want %d", resp.StatusCode, e.Error, tt.status)
			}
			if tt.status == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
				t.Error("a 401 without WWW-Authenticate")
			}
			for _, want := range tt.says {
				if !strings.Contains(e.Error.Message, want) {
					t.Errorf("message %q does not say %q", e.Error.Message, want)
				}
			}
			if tt.bearer != "" && strings.Contains(e.Error.Message, tt.bearer) {
				t.Errorf("message %q echoes the credential", e.Error.Message)
			}
		})
	}
}

// TestNoSharedTokenIsLocalAdmin: a loopback server without FACTORY_API_TOKEN
// lets a request without a credential act as the local admin, but still
// checks an API token that is sent.
func TestNoSharedTokenIsLocalAdmin(t *testing.T) {
	svc := work.New(dbtest.NewDB(t))
	srv := httptest.NewServer(api.New(api.Config{Work: svc, Ready: func(context.Context) error { return nil }, Logger: slog.New(slog.DiscardHandler)}))
	t.Cleanup(srv.Close)
	c := &client{t: t, srv: srv}
	var tok createdToken
	if resp := c.as("", http.MethodPost, "/api/v1/tokens", `{"name":"v","role":"viewer"}`, &tok); resp.StatusCode != http.StatusCreated || tok.CreatedBy != "local" {
		t.Fatalf("create without a credential: %d %+v, want 201 by local", resp.StatusCode, tok)
	}
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/tokens", `{"name":"w","role":"viewer"}`, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a viewer token on a server without a shared token: %d, want 403", resp.StatusCode)
	}
	if resp := c.as(work.TokenPrefix+"x", http.MethodGet, "/api/v1/work", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a malformed API token on a server without a shared token: %d, want 401", resp.StatusCode)
	}
}

// TestAPITokenCannotActAsAWorker: with the launcher on, an operator's token
// is refused wherever it would act as a worker, as the shared token is.
func TestAPITokenCannotActAsAWorker(t *testing.T) {
	c, svc := identityServer(t, map[string]sandbox.Identity{})
	_, op, err := svc.CreateToken(context.Background(), work.TokenInput{Name: "op", Scopes: auth.Operator.Scopes(), CreatedBy: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/workers", "/api/v1/workers/00000000-0000-4000-8000-000000000000/heartbeat"} {
		var e apiError
		if resp := c.as(op, http.MethodPost, path, `{}`, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "workload_identity_required" {
			t.Errorf("POST %s with an operator token: %d %s, want 403 workload_identity_required", path, resp.StatusCode, e.Error.Code)
		}
	}
}

func TestTokenLimitsEnforcement(t *testing.T) {
	c := newServer(t, nil)
	tok := c.createToken(`{"name":"scoped","role":"operator","sources":["argo","github"],"repos":["autobutler-org/quark"]}`)
	if len(tok.Sources) != 2 || tok.Sources[0] != "argo" || tok.Sources[1] != "github" || len(tok.Repos) != 1 || tok.Repos[0] != "autobutler-org/quark" {
		t.Fatalf("created token limits = sources %v repos %v", tok.Sources, tok.Repos)
	}

	// Enqueue by value: allowed source and repo (case-insensitive) succeeds.
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/work",
		`{"source":"github","external_id":"o/q#1","title":"ok","repos":["Autobutler-Org/Quark"]}`, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("allowed enqueue: %d, want 201", resp.StatusCode)
	}

	// Enqueue by value: disallowed source, missing source, disallowed repo, missing repo -> 403 forbidden.
	for name, body := range map[string]string{
		"wrong source": `{"source":"jira","external_id":"FAC-1","title":"x","repos":["autobutler-org/quark"]}`,
		"no source":    `{"title":"x","repos":["autobutler-org/quark"]}`,
		"wrong repo":   `{"source":"github","external_id":"o/f#1","title":"x","repos":["autobutler-org/factory"]}`,
		"no repos":     `{"source":"github","external_id":"o/f#2","title":"x"}`,
	} {
		t.Run("work/"+name, func(t *testing.T) {
			var e apiError
			if resp := c.as(tok.Token, http.MethodPost, "/api/v1/work", body, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "forbidden" {
				t.Errorf("%s: %d %+v, want 403 forbidden", body, resp.StatusCode, e.Error)
			}
		})
	}

	// Batch enqueue: per-item 403 while valid items still succeed.
	var batch batchAnswer
	batchBody := `{"items":[
		{"source":"github","external_id":"o/q#2","title":"good","repos":["autobutler-org/quark"]},
		{"source":"jira","external_id":"FAC-2","title":"bad source","repos":["autobutler-org/quark"]},
		{"source":"github","external_id":"o/f#3","title":"bad repo","repos":["autobutler-org/factory"]}
	]}`
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/work:batch", batchBody, &batch); resp.StatusCode != http.StatusOK {
		t.Fatalf("batch: %d, want 200", resp.StatusCode)
	}
	if len(batch.Results) != 3 || batch.Results[0].Status != http.StatusCreated ||
		batch.Results[1].Status != http.StatusForbidden || batch.Results[1].Error == nil || batch.Results[1].Error.Code != "forbidden" ||
		batch.Results[2].Status != http.StatusForbidden || batch.Results[2].Error == nil || batch.Results[2].Error.Code != "forbidden" {
		t.Errorf("batch results = %+v, want [201, 403 forbidden, 403 forbidden]", batch.Results)
	}

	// Deployments: allowed source and repo succeeds; disallowed source/default source/disallowed repo -> 403.
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/deployments",
		`{"repo":"autobutler-org/quark","environment":"production","status":"success","source":"argo","external_id":"d1"}`, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed deployment: %d, want 200", resp.StatusCode)
	}
	for name, body := range map[string]string{
		"default api source refused": `{"repo":"autobutler-org/quark","environment":"production","status":"success","external_id":"d2"}`,
		"wrong source":               `{"repo":"autobutler-org/quark","environment":"production","status":"success","source":"jenkins","external_id":"d3"}`,
		"wrong repo":                 `{"repo":"autobutler-org/factory","environment":"production","status":"success","source":"argo","external_id":"d4"}`,
	} {
		t.Run("deployments/"+name, func(t *testing.T) {
			var e apiError
			if resp := c.as(tok.Token, http.MethodPost, "/api/v1/deployments", body, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "forbidden" {
				t.Errorf("%s: %d %+v, want 403 forbidden", body, resp.StatusCode, e.Error)
			}
		})
	}

	// Change failures: allowed source and repo succeeds; disallowed source/default source/disallowed repo -> 403.
	if resp := c.as(tok.Token, http.MethodPost, "/api/v1/change-failures",
		`{"repo":"autobutler-org/quark","source":"argo","external_id":"inc-1"}`, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("allowed change failure: %d, want 201", resp.StatusCode)
	}
	for name, body := range map[string]string{
		"default api source refused": `{"repo":"autobutler-org/quark","external_id":"inc-2"}`,
		"wrong source":               `{"repo":"autobutler-org/quark","source":"pager","external_id":"inc-3"}`,
		"wrong repo":                 `{"repo":"autobutler-org/factory","source":"argo","external_id":"inc-4"}`,
	} {
		t.Run("change-failures/"+name, func(t *testing.T) {
			var e apiError
			if resp := c.as(tok.Token, http.MethodPost, "/api/v1/change-failures", body, &e); resp.StatusCode != http.StatusForbidden || e.Error.Code != "forbidden" {
				t.Errorf("%s: %d %+v, want 403 forbidden", body, resp.StatusCode, e.Error)
			}
		})
	}
}
