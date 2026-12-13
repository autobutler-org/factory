package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/autobutler-org/factory/internal/apiclient"
)

const (
	tokenJSON = `{"id":"7d0c6a52-0000-4000-8000-000000000001","name":"deploy-bot","scopes":["work:enqueue"],
"sources":[],"repos":[],"created_by":"shared-token","created_at":"2026-11-18T12:00:00Z","expires_at":"2036-12-18T12:00:00Z","revoked_at":null}`
	limitedTokenJSON = `{"id":"7d0c6a52-0000-4000-8000-000000000003","name":"github-bot","scopes":["work:enqueue","work:write"],
"sources":["argo","github"],"repos":["autobutler-org/quark"],"created_by":"shared-token","created_at":"2026-11-18T12:00:00Z","expires_at":null,"revoked_at":null}`
	viewerJSON = `{"id":"7d0c6a52-0000-4000-8000-000000000002","name":"dashboard","scopes":["work:read"],
"sources":[],"repos":[],"created_by":"token:admin","created_at":"2026-11-17T12:00:00Z","expires_at":null,"revoked_at":"2026-11-18T09:00:00Z"}`
)

func TestTokenCommands(t *testing.T) {
	routes := map[string]reply{
		"POST /api/v1/tokens":             {http.StatusCreated, tokenJSON[:len(tokenJSON)-1] + `,"token":"fat_SECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSE"}`},
		"GET /api/v1/tokens":              ok(`{"tokens":[` + viewerJSON + `,` + tokenJSON + `,` + limitedTokenJSON + `]}`),
		"DELETE /api/v1/tokens/dashboard": ok(viewerJSON),
		"DELETE /api/v1/tokens/nope":      apiError(404, "not_found", "API token nope: not found"),
	}
	cases := map[string][]string{
		"create":              {"tokens", "create", "deploy-bot", "--scopes", "work:enqueue", "--expires-in", "720h"},
		"create_json":         {"tokens", "create", "deploy-bot", "--scopes", "work:enqueue", "--output", "json"},
		"create_no_role":      {"tokens", "create", "deploy-bot"},
		"create_both":         {"tokens", "create", "deploy-bot", "--role", "viewer", "--scopes", "work:read"},
		"create_bad_role":     {"tokens", "create", "deploy-bot", "--role", "root"},
		"create_bad_scope":    {"tokens", "create", "deploy-bot", "--scopes", "work:read,work:delete"},
		"create_bad_expiry":   {"tokens", "create", "deploy-bot", "--role", "viewer", "--expires-in", "-1h"},
		"create_bad_repo":     {"tokens", "create", "deploy-bot", "--role", "operator", "--repos", "quark"},
		"create_empty_source": {"tokens", "create", "deploy-bot", "--role", "operator", "--sources", "github,"},
		"create_no_name":      {"tokens", "create", "--role", "viewer"},
		"list":                {"tokens", "list"},
		"list_json":           {"tokens", "list", "--output", "json"},
		"revoke":              {"tokens", "revoke", "dashboard"},
		"revoke_not_found":    {"tokens", "revoke", "nope"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fakeServer(t, routes)
			golden(t, "tokens/"+name, transcript(t.Context(), args...))
		})
	}
	t.Run("create_limited", func(t *testing.T) {
		var got apiclient.NewToken
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tokens" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(limitedTokenJSON[:len(limitedTokenJSON)-1] + `,"token":"fat_SECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSE"}`))
		}))
		t.Cleanup(srv.Close)
		t.Setenv(serverEnv, srv.URL)
		noStoredLogin(t)
		golden(t, "tokens/create_limited", transcript(t.Context(),
			"tokens", "create", "github-bot", "--scopes", "work:enqueue,work:write",
			"--sources", "argo,github", "--repos", "autobutler-org/quark"))
		if !slices.Equal(got.Sources, []string{"argo", "github"}) || !slices.Equal(got.Repos, []string{"autobutler-org/quark"}) {
			t.Errorf("sent body = %+v, want sources [argo github] and repos [autobutler-org/quark]", got)
		}
	})
	t.Run("list_empty", func(t *testing.T) {
		fakeServer(t, map[string]reply{"GET /api/v1/tokens": ok(`{"tokens":[]}`)})
		golden(t, "tokens/list_empty", transcript(t.Context(), "tokens", "list"))
	})
	t.Run("not_admin", func(t *testing.T) {
		fakeServer(t, map[string]reply{"GET /api/v1/tokens": apiError(403, "insufficient_scope",
			"GET /api/v1/tokens needs the admin scope, which token:ci does not hold. Ask an admin for a token that does ('factory tokens create --scopes admin', or a role that includes it)")})
		golden(t, "tokens/not_admin", transcript(t.Context(), "tokens", "list"))
	})
}
