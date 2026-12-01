package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/signin/signintest"
)

// loginServer is a factory API with sign-in against a fake issuer whose
// person is in groups (factory-devs is operator), set as FACTORY_SERVER,
// with an empty user config directory.
func loginServer(t *testing.T, groups ...string) (*signintest.Issuer, string) {
	t.Helper()
	is := signintest.New(t, "factory", "client-secret", groups...)
	p, err := signin.New(context.Background(), signin.Config{
		Issuer: is.URL, ClientID: "factory", ClientSecret: "client-secret", RedirectURL: "https://factory.test/auth/callback",
		Roles: map[string]auth.Role{"factory-devs": auth.Operator}, CLIClientID: signintest.CLIClientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// GET /auth/cli and GET /api/v1/me need no database.
	srv := httptest.NewServer(api.New(api.Config{
		Ready: func(context.Context) error { return nil }, Token: "shared", Logger: slog.New(slog.DiscardHandler), SignIn: p,
	}))
	t.Cleanup(srv.Close)
	t.Setenv(serverEnv, srv.URL)
	t.Setenv(apiTokenEnv, "")
	noStoredLogin(t)
	return is, srv.URL
}

var clock = regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d`)

// normalize writes the parts of a login transcript that change between
// runs as placeholders.
func normalize(out string, is *signintest.Issuer) string {
	if is != nil {
		out = strings.ReplaceAll(out, is.URL, "$ISSUER")
	}
	return clock.ReplaceAllString(out, "$$TIME")
}

func storedFile(t *testing.T) string {
	t.Helper()
	path, err := signin.LoginPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLogin(t *testing.T) {
	is, _ := loginServer(t, "factory-devs")
	is.DeviceAnswers("authorization_pending", "")
	out := transcript(t.Context(), "login")
	golden(t, "login/ok", normalize(out, is))

	path := storedFile(t)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("nothing stored: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("stored with mode %v, want 0600", info.Mode().Perm())
	}
	l, err := signin.LoadLogin(path)
	if err != nil || l.IDToken == "" || l.RefreshToken == "" {
		t.Fatalf("stored %v, %v", l.Name, err)
	}
	if strings.Contains(out, l.IDToken) || strings.Contains(out, l.RefreshToken) {
		t.Error("login printed the stored tokens")
	}
}

func TestLoginRefusals(t *testing.T) {
	t.Run("denied", func(t *testing.T) {
		is, _ := loginServer(t, "factory-devs")
		is.DeviceAnswers("access_denied")
		golden(t, "login/denied", normalize(transcript(t.Context(), "login"), is))
	})
	t.Run("no_role", func(t *testing.T) {
		is, _ := loginServer(t, "unrelated")
		is.DeviceAnswers("")
		golden(t, "login/no_role", normalize(transcript(t.Context(), "login"), is))
		if _, err := os.Stat(storedFile(t)); err == nil {
			t.Error("a sign-in the server refused was stored")
		}
	})
	t.Run("sign_in_off", func(t *testing.T) {
		fakeServer(t, map[string]reply{"GET /auth/cli": apiError(404, "sign_in_off",
			"this server has no sign-in: set FACTORY_API_TOKEN to an API token an admin created with 'factory tokens create', or ask the server's operator to turn sign-in on (--oidc-issuer)")})
		golden(t, "login/sign_in_off", transcript(t.Context(), "login"))
	})
	t.Run("older_server", func(t *testing.T) {
		fakeServer(t, map[string]reply{"GET /auth/cli": ok("<!doctype html>")})
		golden(t, "login/older_server", transcript(t.Context(), "login"))
	})
	t.Run("no_server", func(t *testing.T) {
		t.Setenv(serverEnv, "")
		golden(t, "login/no_server", transcript(t.Context(), "login"))
	})
	t.Run("unreachable", func(t *testing.T) {
		noStoredLogin(t)
		golden(t, "login/unreachable", transcript(t.Context(), "login", "--server", "http://127.0.0.1:1"))
	})
}

// recorder is a server that answers GET /api/v1/workers and records the
// Authorization header of each request.
type recorder struct {
	mu   sync.Mutex
	seen []string
}

func (rec *recorder) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.seen = append(rec.seen, r.Header.Get("Authorization"))
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"workers":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (rec *recorder) count() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return len(rec.seen)
}

func (rec *recorder) last() string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.seen) == 0 {
		return "<no request>"
	}
	return rec.seen[len(rec.seen)-1]
}

// TestCommandsUseTheStoredSignIn: without FACTORY_API_TOKEN a command
// sends the sign-in stored for its server, refreshing it when it expires.
func TestCommandsUseTheStoredSignIn(t *testing.T) {
	noStoredLogin(t)
	rec := &recorder{}
	server := rec.start(t)
	t.Setenv(serverEnv, server)
	t.Setenv(apiTokenEnv, "")
	path := storedFile(t)
	save := func(l signin.Login) {
		t.Helper()
		if err := signin.SaveLogin(path, l); err != nil {
			t.Fatal(err)
		}
	}
	list := func() (int, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"workers", "list"}, &stdout, &stderr)
		return code, stderr.String()
	}

	save(signin.Login{Server: server, Name: "alice", IDToken: "id-token", Expiry: time.Now().Add(time.Hour)})
	if code, _ := list(); code != 0 || rec.last() != "Bearer id-token" {
		t.Errorf("stored sign-in: exit %d, sent %q", code, rec.last())
	}
	t.Setenv(apiTokenEnv, "env-token")
	if code, _ := list(); code != 0 || rec.last() != "Bearer env-token" {
		t.Errorf("FACTORY_API_TOKEN set: exit %d, sent %q; want the environment's token first", code, rec.last())
	}
	t.Setenv(apiTokenEnv, "")

	save(signin.Login{Server: "http://another.example", IDToken: "id-token", Expiry: time.Now().Add(time.Hour)})
	if code, _ := list(); code != 0 || rec.last() != "" {
		t.Errorf("a sign-in for another server: exit %d, sent %q; want nothing sent", code, rec.last())
	}

	before := rec.count()
	save(signin.Login{Server: server, IDToken: "id-token", Expiry: time.Now().Add(-time.Hour)})
	if code, stderr := list(); code != 1 || !strings.Contains(stderr, "factory login") || rec.count() != before {
		t.Errorf("an expired sign-in: exit %d, stderr %q; want 1, saying to run factory login, and no request", code, stderr)
	}

	// An expired ID token with a refresh token is refreshed and stored.
	is := signintest.New(t, "factory", "client-secret", "factory-devs")
	is.DeviceAnswers("")
	l, err := signin.DeviceLogin(t.Context(), signin.CLIClient{Issuer: is.URL, ClientID: signintest.CLIClientID}, func(signin.DeviceCode) {})
	if err != nil {
		t.Fatal(err)
	}
	l.Server, l.Expiry = server, time.Now().Add(-time.Hour)
	save(l)
	if code, stderr := list(); code != 0 || rec.last() == "Bearer "+l.IDToken || !strings.HasPrefix(rec.last(), "Bearer eyJ") {
		t.Errorf("refresh: exit %d, stderr %q, sent the old token %v", code, stderr, rec.last() == "Bearer "+l.IDToken)
	}
	stored, err := signin.LoadLogin(path)
	if err != nil || stored.RefreshToken == l.RefreshToken || !stored.Expiry.After(time.Now()) {
		t.Errorf("the refreshed sign-in was not stored: %v", err)
	}
}

// TestUnauthorizedOffersLogin: on a terminal, a server that wants a
// sign-in offers factory login; elsewhere nothing is asked.
func TestUnauthorizedOffersLogin(t *testing.T) {
	t.Setenv(apiTokenEnv, "")
	fakeServer(t, map[string]reply{"GET /api/v1/status": {401, `{"error":{"code":"unauthorized","message":"sign in","sign_in_url":"/auth/login"}}`}})
	var stdout, stderr bytes.Buffer
	code := dispatch(t.Context(), []string{"status"}, streams{in: strings.NewReader("n\n"), out: &stdout, err: &stderr, interactive: true})
	if code != 1 || !strings.Contains(stdout.String(), "Sign in now with 'factory login'? [Y/n]") {
		t.Errorf("exit %d, stdout %q; want the offer", code, stdout.String())
	}
	if out := transcript(t.Context(), "status"); strings.Contains(out, "[Y/n]") {
		t.Errorf("a non-interactive run was asked:\n%s", out)
	}
}
