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
