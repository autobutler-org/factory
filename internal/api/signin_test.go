package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/signin/signintest"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sessionCookie = "__Host-factory_session"
	signInCookie  = "__Host-factory_sign_in"
)

type signInEnv struct {
	*client
	is   *signintest.Issuer
	pool *pgxpool.Pool
}

// signInServer is a server with sign-in on, against a fake issuer whose
// person is in groups. factory-admins is admin, factory-devs operator and
// factory-viewers viewer.
func signInServer(t *testing.T, groups ...string) signInEnv {
	t.Helper()
	return signInServerWith(t, token, groups...)
}

// signInServerWith is signInServer with shared as the shared token ("" for
// none). Its CLI client is signintest.CLIClientID.
func signInServerWith(t *testing.T, shared string, groups ...string) signInEnv {
	t.Helper()
	is := signintest.New(t, "factory", "client-secret", groups...)
	p, err := signin.New(context.Background(), signin.Config{
		Issuer: is.URL, ClientID: "factory", ClientSecret: "client-secret", RedirectURL: "https://factory.test/auth/callback",
		Roles:       map[string]auth.Role{"factory-admins": auth.Admin, "factory-devs": auth.Operator, "factory-viewers": auth.Viewer},
		CLIClientID: signintest.CLIClientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := dbtest.NewDB(t)
	srv := httptest.NewServer(api.New(api.Config{
		Work: work.New(pool), Ready: func(context.Context) error { return nil }, Token: shared, Logger: slog.New(slog.DiscardHandler), SignIn: p,
	}))
	t.Cleanup(srv.Close)
	return signInEnv{&client{t: t, srv: srv}, is, pool}
}

// browse sends one request without following redirects, with the cookies
// and headers given as name, value pairs ("Cookie: a=b" style for cookies).
func (e signInEnv) browse(method, path string, cookies map[string]string, headers ...string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader("{}"))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func cookie(t *testing.T, resp *http.Response, name string) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("%s %s set no %s cookie", resp.Request.Method, resp.Request.URL.Path, name)
	return nil
}

// start runs /auth/login and the person's approval at the issuer, and
// returns the callback path and the sign-in cookie.
func (e signInEnv) start(returnTo string) (callback, state string) {
	e.t.Helper()
	resp := e.browse(http.MethodGet, "/auth/login?return_to="+url.QueryEscape(returnTo), nil)
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), e.is.URL+"/authorize?") {
		e.t.Fatalf("login: %d to %s, want a redirect to the issuer", resp.StatusCode, resp.Header.Get("Location"))
	}
	c := cookie(e.t, resp, signInCookie)
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		e.t.Errorf("sign-in cookie %+v, want HttpOnly, Secure, SameSite=Lax, Path=/", c)
	}
	code, state := e.is.Authorize(e.t, resp.Header.Get("Location"))
	if state != c.Value {
		e.t.Fatalf("the issuer got state %q, the cookie holds %q", state, c.Value)
	}
	return "/auth/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state), state
}

// signIn signs alice in and returns her session ID.
func (e signInEnv) signIn() string {
	e.t.Helper()
	callback, state := e.start("/")
	resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
	if resp.StatusCode != http.StatusFound {
		e.t.Fatalf("callback: %d", resp.StatusCode)
	}
	return cookie(e.t, resp, sessionCookie).Value
}

func (e signInEnv) me(session string) (int, map[string]any) {
	e.t.Helper()
	var out map[string]any
	resp := e.browse(http.MethodGet, "/api/v1/me", map[string]string{sessionCookie: session})
	_ = decodeBody(resp, &out)
	return resp.StatusCode, out
}

func TestSignInAndWrite(t *testing.T) {
	e := signInServer(t, "factory-devs", "unrelated")
	callback, state := e.start("/work/123")
	resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/work/123" {
		t.Fatalf("callback: %d to %q, want a redirect back to /work/123", resp.StatusCode, resp.Header.Get("Location"))
	}
	sc := cookie(t, resp, sessionCookie)
	if !sc.HttpOnly || !sc.Secure || sc.SameSite != http.SameSiteStrictMode || sc.Path != "/" || sc.MaxAge != int(api.SessionTTL.Seconds()) {
		t.Errorf("session cookie %+v, want HttpOnly, Secure, SameSite=Strict, Path=/, the session's lifetime", sc)
	}
	if c := cookie(t, resp, signInCookie); c.MaxAge >= 0 {
		t.Errorf("the sign-in cookie was not cleared: %+v", c)
	}

	status, me := e.me(sc.Value)
	csrf, _ := me["csrf_token"].(string)
	if status != http.StatusOK || me["name"] != "alice@example.com" || me["via"] != "session" || csrf == "" {
		t.Fatalf("me: %d %v", status, me)
	}

	it := e.enqueue(`{"title":"x","repos":["o/r"]}`).Item
	path := "/api/v1/work/" + it.ID + "/transitions"
	session := map[string]string{sessionCookie: sc.Value}
	if resp := e.browse(http.MethodPost, path, session, "Content-Type", "application/json"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a write without the CSRF token: %d, want 403", resp.StatusCode)
	}
	if resp := e.browse(http.MethodPost, path, session, "X-CSRF-Token", strings.Repeat("0", 64)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a write with a wrong CSRF token: %d, want 403", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(`{"to":"wont_fix","reason":"by hand"}`))
	req.AddCookie(sc)
	req.Header.Set("X-Csrf-Token", csrf)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a write with the CSRF token: %d, want 200", resp.StatusCode)
	}
	var actor string
	if err := e.pool.QueryRow(context.Background(), `SELECT actor_kind || '/' || actor_id FROM work_events WHERE type = 'transition' AND work_item_id = $1`, it.ID).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if actor != "user/alice@example.com" {
		t.Errorf("the transition was recorded by %s, want user/alice@example.com", actor)
	}

	// A bearer token still works beside sessions.
	if resp := e.do(http.MethodGet, "/api/v1/work", "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("the shared token with sign-in on: %d", resp.StatusCode)
	}
}

func TestSessionRoleIsEnforced(t *testing.T) {
	e := signInServer(t, "factory-viewers")
	session := e.signIn()
	_, me := e.me(session)
	resp := e.browse(http.MethodPost, "/api/v1/work", map[string]string{sessionCookie: session}, "X-CSRF-Token", me["csrf_token"].(string))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a viewer's enqueue: %d, want 403", resp.StatusCode)
	}
}

func TestCallbackRefusals(t *testing.T) {
	e := signInServer(t, "factory-viewers")

	callback, state := e.start("/")
	if resp := e.browse(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a callback without the sign-in cookie: %d, want 400", resp.StatusCode)
	}
	if resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: "another-" + state}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a callback whose state is not the cookie's: %d, want 400", resp.StatusCode)
	}
	if resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state}); resp.StatusCode != http.StatusFound {
		t.Fatalf("the callback itself: %d, want 302", resp.StatusCode)
	}
	var body apiError
	resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body.Error.Message, "/auth/login") {
		t.Errorf("a replayed callback: %d %+v, want 400 that says to sign in again", resp.StatusCode, body.Error)
	}

	callback, state = e.start("/")
	if _, err := e.pool.Exec(context.Background(), `UPDATE sign_ins SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a callback after the sign-in expired: %d, want 400", resp.StatusCode)
	}

	_, state = e.start("/")
	if resp := e.browse(http.MethodGet, "/auth/callback?error=access_denied&state="+url.QueryEscape(state), map[string]string{signInCookie: state}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the issuer's refusal: %d, want 401", resp.StatusCode)
	}

	e.is.SetClaims(func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() })
	callback, state = e.start("/")
	resp = e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body.Error.Message, "Sign in again at /auth/login") {
		t.Errorf("an expired ID token: %d %+v, want 401 that says how to sign in again", resp.StatusCode, body.Error)
	}
	if len(resp.Cookies()) > 0 && cookieNamed(resp, sessionCookie) {
		t.Error("a refused sign-in set a session cookie")
	}
}

func cookieNamed(resp *http.Response, name string) bool {
	for _, c := range resp.Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return true
		}
	}
	return false
}

func TestSignInWithoutARole(t *testing.T) {
	e := signInServer(t, "unrelated")
	callback, state := e.start("/")
	var body apiError
	resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusForbidden || body.Error.Code != "no_role" || cookieNamed(resp, sessionCookie) {
		t.Errorf("a person in no mapped group: %d %+v, want 403 no_role and no session", resp.StatusCode, body.Error)
	}
}

func TestReturnToStaysOnThisServer(t *testing.T) {
	e := signInServer(t, "factory-viewers")
	for _, to := range []string{"//evil.test/x", "https://evil.test", "/\\evil.test", "work", ""} {
		callback, state := e.start(to)
		resp := e.browse(http.MethodGet, callback, map[string]string{signInCookie: state})
		if got := resp.Header.Get("Location"); got != "/" {
			t.Errorf("return_to %q sent the browser to %q, want /", to, got)
		}
	}
}

func TestSessionExpiryAndSignOut(t *testing.T) {
	e := signInServer(t, "factory-viewers")
	session := e.signIn()
	_, me := e.me(session)
	csrf := me["csrf_token"].(string)

	if resp := e.browse(http.MethodPost, "/auth/logout", map[string]string{sessionCookie: session}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("sign-out without the CSRF token: %d, want 403", resp.StatusCode)
	}
	resp := e.browse(http.MethodPost, "/auth/logout", map[string]string{sessionCookie: session}, "X-CSRF-Token", csrf)
	if resp.StatusCode != http.StatusNoContent || cookie(t, resp, sessionCookie).MaxAge >= 0 {
		t.Fatalf("sign-out: %d, want 204 and the cookie cleared", resp.StatusCode)
	}
	if status, _ := e.me(session); status != http.StatusUnauthorized {
		t.Errorf("a signed-out session: %d, want 401", status)
	}

	session = e.signIn()
	if _, err := e.pool.Exec(context.Background(), `UPDATE sessions SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Error struct {
			Code, Message string
			SignInURL     string `json:"sign_in_url"`
		} `json:"error"`
	}
	resp = e.browse(http.MethodGet, "/api/v1/work", map[string]string{sessionCookie: session})
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusUnauthorized || body.Error.SignInURL != "/auth/login" || !strings.Contains(body.Error.Message, "sign in again") {
		t.Errorf("an expired session: %d %+v, want 401 that says to sign in again, with sign_in_url", resp.StatusCode, body.Error)
	}

	// Without a credential the 401 says where to sign in too.
	resp = e.browse(http.MethodGet, "/api/v1/work", nil)
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusUnauthorized || body.Error.SignInURL != "/auth/login" {
		t.Errorf("no credential with sign-in on: %d %+v, want 401 with sign_in_url", resp.StatusCode, body.Error)
	}
}

func TestSignInIsRateLimited(t *testing.T) {
	e := signInServer(t, "factory-viewers")
	limited := false
	for range 25 {
		if resp := e.browse(http.MethodGet, "/auth/login", nil); resp.StatusCode == http.StatusTooManyRequests {
			limited = resp.Header.Get("Retry-After") != ""
			break
		}
	}
	if !limited {
		t.Error("25 sign-ins in a row from one address were all let through")
	}
}

// TestSignInOff: without a provider there are no /auth routes and a session
// cookie is ignored, as before sign-in existed.
func TestSignInOff(t *testing.T) {
	c := newServer(t, nil)
	e := signInEnv{client: c}
	if resp := e.browse(http.MethodGet, "/auth/login", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/auth/login with sign-in off: %d, want 404", resp.StatusCode)
	}
	var off apiError
	resp := e.browse(http.MethodGet, "/auth/cli", nil)
	_ = decodeBody(resp, &off)
	if resp.StatusCode != http.StatusNotFound || off.Error.Code != "sign_in_off" || !strings.Contains(off.Error.Message, "FACTORY_API_TOKEN") {
		t.Errorf("/auth/cli with sign-in off: %d %+v, want 404 sign_in_off naming FACTORY_API_TOKEN", resp.StatusCode, off.Error)
	}
	var body map[string]map[string]any
	resp = e.browse(http.MethodGet, "/api/v1/work", map[string]string{sessionCookie: "anything"})
	_ = decodeBody(resp, &body)
	if resp.StatusCode != http.StatusUnauthorized || body["error"]["sign_in_url"] != nil {
		t.Errorf("a session cookie with sign-in off: %d %v, want 401 without sign_in_url", resp.StatusCode, body)
	}
	var me map[string]any
	c.do(http.MethodGet, "/api/v1/me", "", &me)
	if me["name"] != "shared-token" || me["via"] != "shared" || me["csrf_token"] != nil {
		t.Errorf("me with the shared token: %v", me)
	}
}

// bearer sends one request with an ID token as its bearer token.
func (e signInEnv) bearer(method, path, idToken string, out any) int {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(`{"title":"x","repos":["o/r"]}`))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+idToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = decodeBody(resp, out)
	}
	return resp.StatusCode
}

// TestCLISignIn: the CLI learns the issuer and client from /auth/cli, and
// an ID token for that client is a bearer credential that resolves to the
// same person and role as a browser sign-in.
func TestCLISignIn(t *testing.T) {
	e := signInServer(t, "factory-devs")
	var cli map[string]string
	resp := e.browse(http.MethodGet, "/auth/cli", nil)
	_ = decodeBody(resp, &cli)
	if resp.StatusCode != http.StatusOK || cli["issuer"] != e.is.URL || cli["client_id"] != signintest.CLIClientID {
		t.Fatalf("/auth/cli: %d %v", resp.StatusCode, cli)
	}

	id := e.is.IDToken(t, signintest.CLIClientID, nil)
	var me map[string]any
	if status := e.bearer(http.MethodGet, "/api/v1/me", id, &me); status != http.StatusOK || me["name"] != "alice@example.com" || me["via"] != "sign-in" {
		t.Fatalf("me with an ID token: %d %v", status, me)
	}
	if status := e.bearer(http.MethodPost, "/api/v1/work", id, nil); status != http.StatusCreated {
		t.Errorf("an operator's enqueue: %d, want 201 (no CSRF token: a bearer is not a cookie)", status)
	}
	var actor string
	if err := e.pool.QueryRow(context.Background(), `SELECT actor_kind || '/' || actor_id FROM work_events WHERE type = 'created'`).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if actor != "user/alice@example.com" {
		t.Errorf("the enqueue was recorded by %s, want user/alice@example.com, as a browser sign-in is", actor)
	}
	if status := e.bearer(http.MethodPost, "/api/v1/tokens", id, nil); status != http.StatusForbidden {
		t.Errorf("an operator creating a token: %d, want 403", status)
	}
}

func TestCLISignInRefusals(t *testing.T) {
	e := signInServer(t, "factory-viewers")
	tests := []struct {
		name   string
		aud    string
		edit   func(map[string]any)
		status int
		code   string
	}{
		{name: "expired", edit: func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }, status: 401, code: "unauthorized"},
		{name: "wrong issuer", edit: func(c map[string]any) { c["iss"] = "https://elsewhere.example" }, status: 401, code: "unauthorized"},
		{name: "the web client's token", aud: "factory", status: 401, code: "unauthorized"},
		{name: "no role", edit: func(c map[string]any) { c["groups"] = []string{"unrelated"} }, status: 403, code: "no_role"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aud := tt.aud
			if aud == "" {
				aud = signintest.CLIClientID
			}
			id := e.is.IDToken(t, aud, tt.edit)
			var body apiError
			status := e.bearer(http.MethodGet, "/api/v1/work", id, &body)
			if status != tt.status || body.Error.Code != tt.code || !strings.Contains(body.Error.Message, "factory login") || strings.Contains(body.Error.Message, id) {
				t.Errorf("%d %+v, want %d %s saying to run factory login, without the token", status, body.Error, tt.status, tt.code)
			}
		})
	}
	if status := e.bearer(http.MethodPost, "/api/v1/work", e.is.IDToken(t, signintest.CLIClientID, nil), nil); status != http.StatusForbidden {
		t.Errorf("a viewer's enqueue: %d, want 403", status)
	}
}

// TestSignInWithoutASharedToken: with sign-in on, a server without the
// shared token has authentication on, so no request is the local admin.
func TestSignInWithoutASharedToken(t *testing.T) {
	e := signInServerWith(t, "", "factory-viewers")
	if resp := e.browse(http.MethodGet, "/api/v1/work", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no credential, sign-in on, no shared token: %d, want 401", resp.StatusCode)
	}
	if status := e.bearer(http.MethodGet, "/api/v1/work", e.is.IDToken(t, signintest.CLIClientID, nil), nil); status != http.StatusOK {
		t.Errorf("an ID token: %d, want 200", status)
	}
}

func decodeBody(resp *http.Response, out any) error {
	return json.NewDecoder(resp.Body).Decode(out)
}
