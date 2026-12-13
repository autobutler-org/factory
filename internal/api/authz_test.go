package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/signin/signintest"
	"github.com/autobutler-org/factory/internal/work"
)

// allowed is the endpoint class to role matrix #15 asks for.
var allowed = map[auth.Scope][]auth.Role{
	auth.ScopeRead:    {auth.Viewer, auth.Operator, auth.Admin},
	auth.ScopeEnqueue: {auth.Operator, auth.Admin},
	auth.ScopeWrite:   {auth.Operator, auth.Admin},
	auth.ScopeAdmin:   {auth.Admin},
}

var pathParam = regexp.MustCompile(`\{[a-z_]+\}`)

// call sends method path with bearer (none when empty) and returns the
// status and the error code.
func call(t *testing.T, srv *httptest.Server, bearer, method, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	return resp.StatusCode, body.Error.Code
}

// TestEachRoleAgainstEachEndpointClass sends every /api/v1 route with a
// token of each role, a person signed in by `factory login` in each role, a
// token scoped to one class, the shared token and no credential, and checks
// who is let past authorization.
func TestEachRoleAgainstEachEndpointClass(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	is := signintest.New(t, "factory", "client-secret")
	groups := map[string]auth.Role{}
	for _, role := range auth.Roles() {
		groups["g-"+string(role)] = role
	}
	provider, err := signin.New(ctx, signin.Config{
		Issuer: is.URL, ClientID: "factory", ClientSecret: "client-secret", RedirectURL: "https://factory.test/auth/callback",
		Roles: groups, CLIClientID: signintest.CLIClientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{
		Work: svc, Ready: func(context.Context) error { return nil }, Token: "shared", Logger: slog.New(slog.DiscardHandler), SignIn: provider,
	}))
	t.Cleanup(srv.Close)

	type caller struct {
		name   string
		bearer string
		allows func(auth.Scope) bool
	}
	var callers []caller
	for _, role := range auth.Roles() {
		_, secret, err := svc.CreateToken(ctx, work.TokenInput{Name: string(role), Scopes: role.Scopes(), CreatedBy: "test"})
		if err != nil {
			t.Fatal(err)
		}
		allows := func(s auth.Scope) bool { return slices.Contains(allowed[s], role) }
		id := is.IDToken(t, signintest.CLIClientID, func(c map[string]any) { c["groups"] = []string{"g-" + string(role)} })
		callers = append(callers, caller{string(role), secret, allows}, caller{"signed-in " + string(role), id, allows})
	}
	_, enqueueOnly, err := svc.CreateToken(ctx, work.TokenInput{Name: "enqueue-only", Scopes: []auth.Scope{auth.ScopeEnqueue}, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	callers = append(callers,
		caller{"scoped work:enqueue", enqueueOnly, func(s auth.Scope) bool { return s == auth.ScopeEnqueue }},
		caller{"shared token (bootstrap admin)", "shared", func(auth.Scope) bool { return true }},
	)

	routes := handlers{}.routes()
	if len(routes) < 30 {
		t.Fatalf("only %d routes: the table lost some", len(routes))
	}
	for _, rt := range routes {
		if _, ok := allowed[rt.scope]; !ok {
			t.Errorf("%s needs %q, which is no endpoint class", rt.pattern, rt.scope)
		}
		method, pattern, _ := strings.Cut(rt.pattern, " ")
		path := pathParam.ReplaceAllString(pattern, "00000000-0000-4000-8000-000000000000")
		t.Run(rt.pattern, func(t *testing.T) {
			if status, code := call(t, srv, "", method, path); status != http.StatusUnauthorized || code != "unauthorized" {
				t.Errorf("no credential: %d %s, want 401 unauthorized", status, code)
			}
			for _, c := range callers {
				status, code := call(t, srv, c.bearer, method, path)
				refused := status == http.StatusForbidden && code == "insufficient_scope"
				if c.allows(rt.scope) == refused || status == http.StatusUnauthorized {
					t.Errorf("%s (%s): %d %s, want allowed = %v", c.name, rt.scope, status, code, c.allows(rt.scope))
				}
			}
		})
	}
	if status, _ := call(t, srv, "", http.MethodGet, "/api/v1/me"); status != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/me without a credential: %d, want 401", status)
	}
	if status, _ := call(t, srv, "", http.MethodGet, "/api/v1/no-such-route"); status != http.StatusUnauthorized {
		t.Errorf("an unknown /api/v1 route without a credential: %d, want 401", status)
	}
}

func TestCheckTokenLimitsUnit(t *testing.T) {
	h := handlers{cfg: Config{Logger: slog.New(slog.DiscardHandler)}}
	withPrincipal := func(p auth.Principal) context.Context {
		return context.WithValue(context.Background(), callerKey{}, authenticated{Principal: p, via: "token"})
	}
	tests := []struct {
		name      string
		principal auth.Principal
		source    string
		repos     []string
		wantOK    bool
		wantMsg   []string
	}{
		{
			name:      "unrestricted allows anything",
			principal: auth.Principal{Name: "token:open"},
			source:    "",
			repos:     nil,
			wantOK:    true,
		},
		{
			name:      "source allowed",
			principal: auth.Principal{Name: "token:gh", Sources: []string{"github", "jira"}},
			source:    "github",
			repos:     []string{"o/a"},
			wantOK:    true,
		},
		{
			name:      "source refused",
			principal: auth.Principal{Name: "token:gh", Sources: []string{"github"}},
			source:    "cron",
			repos:     []string{"o/a"},
			wantMsg:   []string{"cron", "token:gh", "github"},
		},
		{
			name:      "empty source refused when token restricts sources",
			principal: auth.Principal{Name: "token:gh", Sources: []string{"github"}},
			source:    "",
			repos:     []string{"o/a"},
			wantMsg:   []string{"requires a source", "token:gh", "github"},
		},
		{
			name:      "repo allowed case-insensitively",
			principal: auth.Principal{Name: "token:repo", Repos: []string{"autobutler-org/quark"}},
			source:    "api",
			repos:     []string{"Autobutler-Org/Quark"},
			wantOK:    true,
		},
		{
			name:      "repo refused",
			principal: auth.Principal{Name: "token:repo", Repos: []string{"autobutler-org/quark"}},
			source:    "api",
			repos:     []string{"autobutler-org/quark", "autobutler-org/factory"},
			wantMsg:   []string{"autobutler-org/factory", "token:repo", "autobutler-org/quark"},
		},
		{
			name:      "empty repos refused when token restricts repos",
			principal: auth.Principal{Name: "token:repo", Repos: []string{"autobutler-org/quark"}},
			source:    "api",
			repos:     nil,
			wantMsg:   []string{"requires a repository", "token:repo", "autobutler-org/quark"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := h.checkTokenLimits(withPrincipal(tt.principal), tt.source, tt.repos)
			if tt.wantOK {
				if err != nil {
					t.Fatalf("checkTokenLimits = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("checkTokenLimits = nil, want error")
			}
			status, code, msg, _ := classify(err)
			if status != http.StatusForbidden || code != "forbidden" {
				t.Fatalf("classify = %d %q, want 403 forbidden", status, code)
			}
			for _, want := range tt.wantMsg {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not contain %q", msg, want)
				}
			}
		})
	}
}

func TestListWorkMineValidationUnit(t *testing.T) {
	h := handlers{cfg: Config{Logger: slog.New(slog.DiscardHandler)}}
	tests := []struct {
		name  string
		query string
	}{
		{name: "invalid mine value", query: "mine=yes"},
		{name: "mine with claimed_by", query: "mine=true&claimed_by=00000000-0000-4000-8000-000000000001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/work?"+tt.query, nil)
			req = withCaller(req, auth.Principal{Name: "token:alice", Scopes: auth.Viewer.Scopes()}, "token", "")
			rec := httptest.NewRecorder()
			h.listWork(rec, req)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("GET /api/v1/work?%s = %d %s, want 422", tt.query, rec.Code, rec.Body.String())
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code != "invalid_request" {
				t.Errorf("error body = %s, want invalid_request", rec.Body.String())
			}
		})
	}
}

func TestTokenLimitEnforcementUnit(t *testing.T) {
	h := handlers{cfg: Config{Logger: slog.New(slog.DiscardHandler)}}
	ctx := context.WithValue(context.Background(), callerKey{}, authenticated{
		Principal: auth.Principal{
			Name:    "token:scoped",
			Scopes:  auth.Operator.Scopes(),
			Sources: []string{"argo", "github"},
			Repos:   []string{"autobutler-org/quark"},
		},
		via: "token",
	})

	t.Run("enqueueItem refuses wrong source", func(t *testing.T) {
		o := h.enqueueItem(ctx, []byte(`{"source":"jira","external_id":"FAC-1","title":"x","repos":["autobutler-org/quark"]}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("enqueueItem = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
	t.Run("enqueueItem refuses wrong repo", func(t *testing.T) {
		o := h.enqueueItem(ctx, []byte(`{"source":"github","external_id":"o/f#1","title":"x","repos":["autobutler-org/factory"]}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("enqueueItem = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
	t.Run("deploymentCall refuses default api source", func(t *testing.T) {
		_, _, o := h.deploymentCall(ctx, []byte(`{"repo":"autobutler-org/quark","environment":"production","status":"success","external_id":"d1"}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("deploymentCall = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
	t.Run("deploymentCall refuses wrong repo", func(t *testing.T) {
		_, _, o := h.deploymentCall(ctx, []byte(`{"repo":"autobutler-org/factory","environment":"production","status":"success","source":"argo","external_id":"d2"}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("deploymentCall = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
	t.Run("failureCall refuses default api source", func(t *testing.T) {
		_, _, o := h.failureCall(ctx, []byte(`{"repo":"autobutler-org/quark","external_id":"inc-1"}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("failureCall = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
	t.Run("failureCall refuses wrong repo", func(t *testing.T) {
		_, _, o := h.failureCall(ctx, []byte(`{"repo":"autobutler-org/factory","source":"argo","external_id":"inc-2"}`), "")
		if status, code, _, _ := classify(o.err); status != http.StatusForbidden || code != "forbidden" {
			t.Errorf("failureCall = %v (%d %s), want 403 forbidden", o.err, status, code)
		}
	})
}
