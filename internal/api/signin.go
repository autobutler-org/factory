package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/previewproxy"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/work"
)

const (
	// SessionTTL is how long a sign-in lasts. The role is the one the
	// person had at sign-in until then.
	SessionTTL = 12 * time.Hour
	// The cookies. __Host- makes the browser require Secure and Path=/ and
	// refuse a Domain, so no other host can set them.
	sessionCookie = "__Host-factory_session"
	signInCookie  = "__Host-factory_sign_in"
	// csrfHeader carries a session's CSRF token on every write.
	csrfHeader = "X-Csrf-Token" // X-CSRF-Token, in Go's canonical form
	loginPath  = "/auth/login"
	// signInRate is how many sign-in requests (login and callback) one
	// address may make a minute.
	signInRate = 20
)

// login is GET /auth/login?return_to=/path: it starts a sign-in and sends
// the browser to the issuer.
func (h handlers) login(w http.ResponseWriter, r *http.Request) {
	if !h.allowSignIn(w, r) {
		return
	}
	a, authURL := h.cfg.SignIn.Start()
	err := h.cfg.Work.StartSignIn(r.Context(), work.PendingSignIn{
		State: a.State, Nonce: a.Nonce, Verifier: a.Verifier, ReturnTo: localPath(r.URL.Query().Get("return_to")),
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// Lax, so the browser sends it on the issuer's redirect back.
	setCookie(w, signInCookie, a.State, int(work.SignInTTL.Seconds()), http.SameSiteLaxMode)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// callback is GET /auth/callback: the issuer sends the browser back with a
// code. The state must be the one this browser's cookie holds and one the
// server is waiting for; it works once.
func (h handlers) callback(w http.ResponseWriter, r *http.Request) {
	if !h.allowSignIn(w, r) {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	cookie, err := r.Cookie(signInCookie)
	setCookie(w, signInCookie, "", -1, http.SameSiteLaxMode)
	const again = ". Sign in again at " + loginPath
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		writeError(w, r, http.StatusBadRequest, "sign_in_failed", "this sign-in did not start in this browser, or took longer than "+
			work.SignInTTL.String()+again, nil)
		return
	}
	pending, err := h.cfg.Work.TakeSignIn(r.Context(), state)
	if errors.Is(err, work.ErrNotFound) {
		writeError(w, r, http.StatusBadRequest, "sign_in_failed", "this sign-in was already used or took longer than "+work.SignInTTL.String()+again, nil)
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if e := q.Get("error"); e != "" {
		h.cfg.Logger.WarnContext(r.Context(), "sign-in refused by the issuer", "error", e, "description", q.Get("error_description"))
		writeError(w, r, http.StatusUnauthorized, "sign_in_failed", "the identity provider did not sign you in ("+e+")"+again, nil)
		return
	}
	person, err := h.cfg.SignIn.Finish(r.Context(), q.Get("code"), signin.Attempt{State: state, Nonce: pending.Nonce, Verifier: pending.Verifier})
	switch {
	case errors.Is(err, signin.ErrNoRole):
		h.cfg.Logger.WarnContext(r.Context(), "sign-in without a role", "err", err)
		writeError(w, r, http.StatusForbidden, "no_role", "you signed in, but you are in no group that has a factory role. "+
			"Ask an admin to add you to one, then sign in again at "+loginPath, nil)
		return
	case errors.Is(err, signin.ErrRefused):
		h.cfg.Logger.WarnContext(r.Context(), "sign-in refused", "err", err)
		writeError(w, r, http.StatusUnauthorized, "sign_in_failed", "the identity provider's answer could not be verified"+again, nil)
		return
	case err != nil:
		h.fail(w, r, err)
		return
	}
	id, err := h.cfg.Work.CreateSession(r.Context(), work.NewSession{Subject: person.Subject, Name: person.Name, Scopes: person.Role.Scopes()}, SessionTTL)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.cfg.Logger.InfoContext(r.Context(), "signed in", "name", person.Name, "subject", person.Subject, "role", person.Role)
	// Strict: no other site's page can make the browser send it.
	setCookie(w, sessionCookie, id, int(SessionTTL.Seconds()), http.SameSiteStrictMode)
	http.Redirect(w, r, pending.ReturnTo, http.StatusFound)
}

// logout is POST /auth/logout: it ends the session and clears its cookie.
func (h handlers) logout(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !validCSRF(r, c.Value) {
		writeError(w, r, http.StatusForbidden, "csrf_failed", "sign out from the factory's own page: the request lacks this session's "+csrfHeader, nil)
		return
	}
	if err := h.cfg.Work.EndSession(r.Context(), c.Value); err != nil {
		h.fail(w, r, err)
		return
	}
	setCookie(w, sessionCookie, "", -1, http.SameSiteStrictMode)
	w.WriteHeader(http.StatusNoContent)
}

// authPreview is GET /auth/preview?pod=<pod>&return_to=<path>: it verifies the
// caller's session or credential and authorization for the preview's work item,
// mints a single-use callback code, and redirects to the preview host.
func (h handlers) authPreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	domain := h.previewDomain()
	if domain == "" {
		writeError(w, r, http.StatusNotFound, "previews_off", "live previews are not configured on this server (set --preview-domain)", nil)
		return
	}
	pod := strings.TrimSpace(r.URL.Query().Get("pod"))
	if pod == "" {
		writeError(w, r, http.StatusBadRequest, "malformed_request", "query parameter pod is required", nil)
		return
	}
	returnTo := localPath(r.URL.Query().Get("return_to"))

	p, subject, ok := h.authenticatePreviewUser(w, r)
	if !ok {
		return
	}

	target, err := h.cfg.Work.PreviewTargetByPod(r.Context(), pod)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	item, err := h.cfg.Work.Get(r.Context(), target.WorkItemID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !p.Allows(auth.ScopeRead) {
		h.cfg.Logger.WarnContext(r.Context(), "refused preview auth: insufficient scope", "principal", p.Name, "pod", pod)
		writeError(w, r, http.StatusForbidden, "forbidden", fmt.Sprintf("preview access needs the %s scope, which %s does not hold", auth.ScopeRead, p.Name), nil)
		return
	}
	itemSource := ""
	if item.Source != nil {
		itemSource = *item.Source
	}
	if !p.AllowsSource(itemSource) {
		h.cfg.Logger.WarnContext(r.Context(), "refused preview auth: source not allowed", "principal", p.Name, "source", itemSource, "pod", pod)
		writeError(w, r, http.StatusForbidden, "forbidden", fmt.Sprintf("source %q is not allowed by %s", itemSource, p.Name), nil)
		return
	}
	repos := item.Repos
	if len(repos) == 0 && target.Repo != "" {
		repos = []string{target.Repo}
	}
	if bad, allowed := p.AllowsRepos(repos); !allowed {
		h.cfg.Logger.WarnContext(r.Context(), "refused preview auth: repo not allowed", "principal", p.Name, "repo", bad, "pod", pod)
		writeError(w, r, http.StatusForbidden, "forbidden", fmt.Sprintf("repository %q is not allowed by %s", bad, p.Name), nil)
		return
	}

	code, err := h.cfg.Work.CreatePreviewAuthCode(r.Context(), work.NewPreviewAuthCode{
		PodName:    target.PodName,
		WorkItemID: target.WorkItemID,
		Subject:    subject,
		Name:       p.Name,
		Scopes:     p.Scopes,
		ReturnTo:   returnTo,
	}, work.PreviewAuthCodeTTL)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	scheme := "https"
	if h.cfg.PublicURL != nil && h.cfg.PublicURL.Scheme == "http" && !h.isHTTPS(r) {
		scheme = "http"
	}
	callback := fmt.Sprintf("%s://%s.%s%s?code=%s", scheme, target.PodName, domain, previewproxy.CallbackPath, url.QueryEscape(code))
	http.Redirect(w, r, callback, http.StatusFound)
}

func (h handlers) authenticatePreviewUser(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	presented, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	hasBearer = hasBearer && presented != ""
	if hasBearer {
		want := sha256.Sum256([]byte(h.cfg.Token))
		got := sha256.Sum256([]byte(presented))
		switch {
		case h.cfg.Token != "" && subtle.ConstantTimeCompare(got[:], want[:]) == 1:
			return sharedPrincipal(), "shared-token", true
		case strings.HasPrefix(presented, work.TokenPrefix):
			p, err := h.cfg.Work.TokenPrincipal(r.Context(), presented)
			if err != nil {
				h.refuseToken(w, r, err)
				return auth.Principal{}, "", false
			}
			return p, p.Name, true
		case h.cfg.SignIn != nil && isJWT(presented):
			person, err := h.cfg.SignIn.Bearer(r.Context(), presented)
			switch {
			case errors.Is(err, signin.ErrNoRole):
				writeError(w, r, http.StatusForbidden, "no_role", "you signed in, but you are in no group that has a factory role", nil)
				return auth.Principal{}, "", false
			case errors.Is(err, signin.ErrRefused):
				h.unauthorized(w, r, `, error="invalid_token"`, "the server refused your sign-in; run 'factory login' to sign in again")
				return auth.Principal{}, "", false
			case err != nil:
				h.fail(w, r, err)
				return auth.Principal{}, "", false
			}
			return auth.Principal{Name: person.Name, Scopes: person.Role.Scopes()}, person.Subject, true
		default:
			h.unauthorized(w, r, `, error="invalid_token"`, "invalid bearer credential for preview authentication")
			return auth.Principal{}, "", false
		}
	}

	if h.cfg.SignIn != nil {
		if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
			p, subject, err := h.cfg.Work.SessionInfo(r.Context(), c.Value)
			switch {
			case err == nil:
				return p, subject, true
			case errors.Is(err, work.ErrNotFound), errors.Is(err, work.ErrSessionExpired):
				setCookie(w, sessionCookie, "", -1, http.SameSiteStrictMode)
			default:
				h.fail(w, r, err)
				return auth.Principal{}, "", false
			}
		}
		http.Redirect(w, r, loginPath+"?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return auth.Principal{}, "", false
	}

	if h.cfg.Token == "" {
		return localPrincipal(), "local", true
	}

	h.unauthorized(w, r, "", "send an API token or sign in to open a live preview")
	return auth.Principal{}, "", false
}

// cliClient is GET /auth/cli: the issuer and client `factory login` signs
// in with. It answers without a credential, because it is how a person
// gets one, and says nothing that is secret.
func (h handlers) cliClient(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SignIn == nil {
		writeError(w, r, http.StatusNotFound, "sign_in_off", "this server has no sign-in: set FACTORY_API_TOKEN to an API token "+
			"an admin created with 'factory tokens create', or ask the server's operator to turn sign-in on (--oidc-issuer)", nil)
		return
	}
	c, ok := h.cfg.SignIn.CLI()
	if !ok {
		writeError(w, r, http.StatusNotFound, "cli_sign_in_off", "this server signs people in from the browser only: "+
			"ask its operator to set --oidc-cli-client-id, or set FACTORY_API_TOKEN to an API token ('factory tokens create')", nil)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// idToken authenticates a request by the ID token `factory login`
// obtained: the same person and role as a browser sign-in. It is a bearer
// token, not a cookie, so writes need no CSRF token.
func (h handlers) idToken(w http.ResponseWriter, r *http.Request, raw string, people http.Handler) {
	person, err := h.cfg.SignIn.Bearer(r.Context(), raw)
	switch {
	case errors.Is(err, signin.ErrNoRole):
		h.cfg.Logger.WarnContext(r.Context(), "CLI sign-in without a role", "err", err)
		writeError(w, r, http.StatusForbidden, "no_role", "you signed in, but you are in no group that has a factory role. "+
			"Ask an admin to add you to one, then run 'factory login' again", nil)
		return
	case errors.Is(err, signin.ErrRefused):
		h.unauthorized(w, r, `, error="invalid_token"`, "the server refused your sign-in ("+strings.TrimPrefix(err.Error(), signin.ErrRefused.Error()+": ")+"); run 'factory login' to sign in again")
		return
	case err != nil:
		h.fail(w, r, err)
		return
	}
	people.ServeHTTP(w, withCaller(r, auth.Principal{Name: person.Name, Scopes: person.Role.Scopes()}, "sign-in", ""))
}

// isJWT reports whether a bearer token has the shape of a JWT: three
// base64url parts, the first a JSON object ("eyJ" is "{\"" encoded).
func isJWT(s string) bool {
	return strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

// session authenticates a request by its session cookie. Writes must also
// carry the session's CSRF token.
func (h handlers) session(w http.ResponseWriter, r *http.Request, people http.Handler) {
	c, _ := r.Cookie(sessionCookie)
	p, err := h.cfg.Work.SessionPrincipal(r.Context(), c.Value)
	switch {
	case errors.Is(err, work.ErrNotFound), errors.Is(err, work.ErrSessionExpired):
		setCookie(w, sessionCookie, "", -1, http.SameSiteStrictMode)
		h.unauthorized(w, r, "", "your sign-in session has expired or was ended; sign in again at "+loginPath)
		return
	case err != nil:
		h.fail(w, r, err)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !validCSRF(r, c.Value) {
		writeError(w, r, http.StatusForbidden, "csrf_failed", "a write with a sign-in session needs the "+csrfHeader+
			" header that GET /api/v1/me returns; reload the page and try again", nil)
		return
	}
	people.ServeHTTP(w, withCaller(r, p, "session", csrfToken(c.Value)))
}

// me is GET /api/v1/me: who the caller is, and for a session the CSRF
// token its writes carry.
func (h handlers) me(w http.ResponseWriter, r *http.Request) {
	a, _ := r.Context().Value(callerKey{}).(authenticated)
	out := map[string]any{"name": a.Name, "scopes": a.Scopes, "via": a.via}
	if a.via == "session" {
		out["csrf_token"] = a.csrf
		out["sign_out_url"] = "/auth/logout"
	}
	writeJSON(w, http.StatusOK, out)
}

// csrfToken is derived from the session ID, so only a page that can read
// the session's own replies knows it, and nothing more is stored.
func csrfToken(sessionID string) string {
	sum := sha256.Sum256([]byte("factory csrf\x00" + sessionID))
	return hex.EncodeToString(sum[:])
}

func validCSRF(r *http.Request, sessionID string) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(csrfToken(sessionID))) == 1
}

func (h handlers) allowSignIn(w http.ResponseWriter, r *http.Request) bool {
	if h.limiter.Allow(h.clientAddr(r), time.Now()) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	writeError(w, r, http.StatusTooManyRequests, "rate_limited", "too many sign-in requests from this address; wait a minute and try again", nil)
	return false
}

// clientAddr is the address a request came from. When the TCP peer is in
// Config.TrustedProxies and X-Forwarded-For is set, it walks the forwarded
// addresses right to left, skipping trusted proxies, and returns the first
// untrusted valid address; otherwise it returns the TCP peer address.
func (h handlers) clientAddr(r *http.Request) string {
	peer := peerHost(r.RemoteAddr)
	if !h.isTrustedPeer(r) {
		return peer
	}
	xff := r.Header.Values("X-Forwarded-For")
	for i := len(xff) - 1; i >= 0; i-- {
		parts := strings.Split(xff[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			s := strings.TrimSpace(parts[j])
			if s == "" {
				continue
			}
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return peer
			}
			if !h.isTrustedAddr(addr) {
				return addr.Unmap().String()
			}
		}
	}
	return peer
}

// localPath is p when it is a path on this server, else "/": a sign-in
// never sends the browser to another site.
func localPath(p string) string {
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, "\\") {
		return "/"
	}
	return p
}

func hasCookie(r *http.Request, name string) bool {
	c, err := r.Cookie(name)
	return err == nil && c.Value != ""
}

func setCookie(w http.ResponseWriter, name, value string, maxAge int, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: true, SameSite: sameSite})
}
