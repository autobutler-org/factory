// Package previewproxy authenticates and reverse-proxies browser requests for
// live previews of in-review work (#29). Requests arriving on
// <pod>.<domain> are matched strictly against previews recorded in the
// database, authenticated with a host-scoped __Host-factory_preview cookie
// minted via a single-use callback code from the main factory origin, and
// forwarded to the preview pod over HTTP/1.1 with unbuffered SSE and WebSocket
// upgrade passthrough.
//
// The proxy strips factory cookies, CSRF headers, spoofed X-Factory-* headers,
// and factory bearer credentials before forwarding, sets X-Factory-User to the
// authenticated viewer, and strips or drops upstream Set-Cookie headers that
// target factory cookies or non-host domains. It renders auto-refreshing
// starting pages and 410 Gone ended pages when a preview is not ready.
//
// The package holds no SQL, no state rules, and no listener; internal/api
// dispatches preview hosts to it and cmd/factory wires its callbacks.
package previewproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

const (
	// CookieName is the host-only preview session cookie set on each preview
	// hostname (<pod>.<domain>).
	CookieName = "__Host-factory_preview"
	// CallbackPath receives the single-use auth code minted by GET /auth/preview
	// on the main factory origin and exchanges it for CookieName.
	CallbackPath = "/__factory_preview/callback"
	// UserHeader identifies the authenticated factory user to the previewed app.
	UserHeader = "X-Factory-User"
	// DefaultMaxRequestBytes caps request bodies forwarded to a preview server.
	DefaultMaxRequestBytes int64 = 10 << 20
	// DefaultIdleTimeout is the idle timeout for upstream preview connections.
	DefaultIdleTimeout = 5 * time.Minute
	// SessionCookieMaxAge is the lifetime of CookieName in seconds (1 hour).
	SessionCookieMaxAge = 3600
)

var (
	// ErrNotFound reports a missing preview, auth code, or preview session.
	ErrNotFound = errors.New("preview not found")
	// ErrUnauthorized reports an invalid, expired, or mismatched preview code or session.
	ErrUnauthorized = errors.New("preview unauthorized")
)

// Target is the server-side routing target for a preview pod.
type Target struct {
	ID         string
	WorkItemID string
	Repo       string
	Branch     string
	CommitSHA  string
	PodName    string
	PodIP      string
	Port       int
	URL        string
	State      string
	StopReason string
}

// Session is an authenticated preview viewer bound to one preview pod.
type Session struct {
	PodName    string
	WorkItemID string
	Subject    string
	Name       string
}

// CodeExchange is the result of consuming a single-use preview callback code.
type CodeExchange struct {
	CookieValue string
	ReturnTo    string
	Subject     string
	Name        string
}

// Config configures a Preview Proxy.
type Config struct {
	// Domain is the base domain for preview URLs (for example "previews.example.dev").
	// Required. Normalized to lowercase without leading or trailing dots.
	Domain string
	// PublicURL is the main factory origin (for example "https://factory.example.com")
	// used for authentication redirects and links back to work items. Required.
	PublicURL *url.URL
	// MaxRequestBytes caps request bodies forwarded to a preview. Zero defaults
	// to DefaultMaxRequestBytes.
	MaxRequestBytes int64
	// IdleTimeout is the upstream transport idle connection timeout. Zero
	// defaults to DefaultIdleTimeout.
	IdleTimeout time.Duration
	// SharedToken, when set, is also stripped if sent in an Authorization Bearer
	// header to a preview.
	SharedToken string
	// LookupPod looks up a preview strictly by pod name. Required.
	LookupPod func(ctx context.Context, podName string) (Target, error)
	// AuthenticateCookie verifies a __Host-factory_preview cookie for podName. Required.
	AuthenticateCookie func(ctx context.Context, podName, cookieVal string) (Session, error)
	// ExchangeCode consumes a single-use callback code for podName and mints a
	// preview session cookie. Required.
	ExchangeCode func(ctx context.Context, podName, code string) (CodeExchange, error)
	// RecordFirstOpen records the first authenticated open of previewID by actorName.
	// Optional.
	RecordFirstOpen func(ctx context.Context, previewID, actorName string) error
	// LatestActive returns the newest active preview for (workItemID, repo), if
	// any, so an ended preview page can link to its replacement. Optional.
	LatestActive func(ctx context.Context, workItemID, repo string) (Target, error)
	// OnProxyRequest is called after a proxied upstream response (or 502 error)
	// with its status class ("1xx", "2xx", "3xx", "4xx", "5xx"). Optional.
	OnProxyRequest func(statusClass string)
	// Transport overrides the upstream HTTP round tripper, for tests. Nil uses a
	// cloned HTTP/1.1 http.DefaultTransport with ForceAttemptHTTP2 disabled so
	// WebSocket upgrades and unbuffered SSE pass through.
	Transport http.RoundTripper
	// Logger logs proxy errors. Nil discards logs.
	Logger *slog.Logger
}

// Proxy handles HTTP, SSE, and WebSocket traffic for live preview subdomains.
type Proxy struct {
	domain          string
	publicURL       url.URL
	maxRequestBytes int64
	sharedTokenHash [32]byte
	hasSharedToken  bool
	lookupPod       func(ctx context.Context, podName string) (Target, error)
	authCookie      func(ctx context.Context, podName, cookieVal string) (Session, error)
	exchangeCode    func(ctx context.Context, podName, code string) (CodeExchange, error)
	recordFirstOpen func(ctx context.Context, previewID, actorName string) error
	latestActive    func(ctx context.Context, workItemID, repo string) (Target, error)
	onProxyRequest  func(statusClass string)
	transport       http.RoundTripper
	logger          *slog.Logger
}

// NormalizeDomain trims whitespace and leading/trailing dots, lowercases raw,
// and verifies it is a valid DNS domain name without scheme, path, or port.
func NormalizeDomain(raw string) (string, error) {
	d := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "."))
	if d == "" {
		return "", errors.New("preview domain is empty")
	}
	if len(d) > 253 || strings.ContainsAny(d, "/:\\ \t\r\n") {
		return "", fmt.Errorf("preview domain %q must be a bare DNS hostname (for example previews.example.dev)", raw)
	}
	for label := range strings.SplitSeq(d, ".") {
		if !isDNSLabel(label) {
			return "", fmt.Errorf("preview domain %q contains invalid DNS label %q", raw, label)
		}
	}
	return d, nil
}

// New validates cfg and constructs a Proxy.
func New(cfg Config) (*Proxy, error) {
	domain, err := NormalizeDomain(cfg.Domain)
	if err != nil {
		return nil, fmt.Errorf("previewproxy: %w", err)
	}
	if cfg.PublicURL == nil || cfg.PublicURL.Scheme == "" || cfg.PublicURL.Host == "" {
		return nil, errors.New("previewproxy: PublicURL with scheme and host is required")
	}
	if cfg.LookupPod == nil {
		return nil, errors.New("previewproxy: LookupPod is required")
	}
	if cfg.AuthenticateCookie == nil {
		return nil, errors.New("previewproxy: AuthenticateCookie is required")
	}
	if cfg.ExchangeCode == nil {
		return nil, errors.New("previewproxy: ExchangeCode is required")
	}
	maxBytes := cfg.MaxRequestBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxRequestBytes
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	transport := cfg.Transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ForceAttemptHTTP2 = false
		t.IdleConnTimeout = idleTimeout
		t.ResponseHeaderTimeout = 0
		transport = t
	}
	p := &Proxy{
		domain:          domain,
		publicURL:       *cfg.PublicURL,
		maxRequestBytes: maxBytes,
		lookupPod:       cfg.LookupPod,
		authCookie:      cfg.AuthenticateCookie,
		exchangeCode:    cfg.ExchangeCode,
		recordFirstOpen: cfg.RecordFirstOpen,
		latestActive:    cfg.LatestActive,
		onProxyRequest:  cfg.OnProxyRequest,
		transport:       transport,
		logger:          logger,
	}
	if cfg.SharedToken != "" {
		p.sharedTokenHash = sha256.Sum256([]byte(cfg.SharedToken))
		p.hasSharedToken = true
	}
	return p, nil
}

// Domain returns the normalized base preview domain.
func (p *Proxy) Domain() string { return p.domain }

// MaxRequestBytes returns the configured request body size limit for preview requests.
func (p *Proxy) MaxRequestBytes() int64 { return p.maxRequestBytes }

// HostPod extracts the single DNS-label pod name from host when host matches
// <pod>.<Domain> (with an optional port). Nested subdomains, bare Domain, and
// invalid DNS labels return ("", false).
func (p *Proxy) HostPod(host string) (string, bool) {
	if host == "" {
		return "", false
	}
	h := host
	if strings.Contains(h, ":") {
		parsed, _, err := net.SplitHostPort(h)
		if err != nil {
			return "", false
		}
		h = parsed
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	suffix := "." + p.domain
	pod, ok := strings.CutSuffix(h, suffix)
	if !ok || pod == "" || strings.Contains(pod, ".") || !isDNSLabel(pod) {
		return "", false
	}
	return pod, true
}

// ServeHTTP authenticates and serves a preview host request.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pod, ok := p.HostPod(r.Host)
	if !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	target, err := p.lookupPod(r.Context(), pod)
	if err != nil {
		if isNotFound(err) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		p.logger.ErrorContext(r.Context(), "preview proxy pod lookup failed", "pod", pod, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if r.URL.Path == CallbackPath {
		p.serveCallback(w, r, pod, target)
		return
	}

	sess, ok := p.authenticate(w, r, pod)
	if !ok {
		return
	}

	switch target.State {
	case work.PreviewStarting:
		p.renderStarting(w, target)
	case work.PreviewStopped, work.PreviewFailed:
		p.renderEnded(w, r, target)
	case work.PreviewReady:
		p.proxyReady(w, r, pod, target, sess)
	default:
		p.logger.WarnContext(r.Context(), "preview proxy unexpected target state", "pod", pod, "state", target.State)
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
	}
}

func (p *Proxy) serveCallback(w http.ResponseWriter, r *http.Request, pod string, target Target) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "Missing preview authorization code", http.StatusBadRequest)
		return
	}
	ex, err := p.exchangeCode(r.Context(), pod, code)
	if err != nil {
		if isNotFound(err) || isUnauthorized(err) {
			http.Error(w, "This preview sign-in link has expired or was already used. Reload the preview URL to sign in again.", http.StatusUnauthorized)
			return
		}
		p.logger.ErrorContext(r.Context(), "preview proxy callback exchange failed", "pod", pod, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if p.recordFirstOpen != nil && target.ID != "" {
		if err := p.recordFirstOpen(r.Context(), target.ID, ex.Name); err != nil {
			p.logger.WarnContext(r.Context(), "preview proxy failed to record first open", "preview_id", target.ID, "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    ex.CookieValue,
		Path:     "/",
		MaxAge:   SessionCookieMaxAge,
		HttpOnly: true,
		Secure:   p.isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, safeReturnTo(ex.ReturnTo), http.StatusFound)
}

func (p *Proxy) authenticate(w http.ResponseWriter, r *http.Request, pod string) (Session, bool) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		p.redirectToAuth(w, r, pod, false)
		return Session{}, false
	}
	sess, err := p.authCookie(r.Context(), pod, c.Value)
	if err != nil {
		if isNotFound(err) || isUnauthorized(err) {
			p.redirectToAuth(w, r, pod, true)
			return Session{}, false
		}
		p.logger.ErrorContext(r.Context(), "preview proxy session verification failed", "pod", pod, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return Session{}, false
	}
	return sess, true
}

func (p *Proxy) redirectToAuth(w http.ResponseWriter, r *http.Request, pod string, clearCookie bool) {
	w.Header().Set("Cache-Control", "no-store")
	if clearCookie {
		http.SetCookie(w, &http.Cookie{
			Name:     CookieName,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   p.isHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
	}
	u := p.publicURL
	u.Path = strings.TrimSuffix(u.Path, "/") + "/auth/preview"
	q := url.Values{}
	q.Set("pod", pod)
	q.Set("return_to", safeReturnTo(r.URL.RequestURI()))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *Proxy) proxyReady(w http.ResponseWriter, r *http.Request, pod string, target Target, sess Session) {
	if target.PodIP == "" || target.Port < 1024 || target.Port > 65535 {
		p.recordStatus(http.StatusBadGateway)
		p.logger.WarnContext(r.Context(), "preview target missing pod IP or valid port", "pod", pod, "pod_ip", target.PodIP, "port", target.Port)
		http.Error(w, "Preview upstream target is unavailable", http.StatusBadGateway)
		return
	}

	// Clear read and write deadlines so WebSockets and long-lived SSE streams
	// outlive http.Server.ReadTimeout and WriteTimeout.
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		p.logger.WarnContext(r.Context(), "preview proxy could not clear read deadline", "pod", pod, "err", err)
	}
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		p.logger.WarnContext(r.Context(), "preview proxy could not clear write deadline", "pod", pod, "err", err)
	}

	upstream := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(target.PodIP, strconv.Itoa(target.Port)),
	}
	previewHost := pod + "." + p.domain
	isHTTPS := p.isHTTPS(r)

	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     p.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if isHTTPS {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}

			scrubRequestCookies(pr.In, pr.Out.Header)
			pr.Out.Header.Del("X-Csrf-Token")
			stripFactoryHeaders(pr.Out.Header)
			p.scrubAuthorization(pr.Out.Header)
			pr.Out.Header.Set(UserHeader, sess.Name)
		},
		ModifyResponse: func(resp *http.Response) error {
			p.recordStatus(resp.StatusCode)
			scrubResponseCookies(resp.Header, previewHost)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			p.recordStatus(http.StatusBadGateway)
			p.logger.WarnContext(req.Context(), "preview proxy upstream error", "pod", pod, "method", req.Method, "path", req.URL.Path, "err", err)
			rw.Header().Set("Cache-Control", "no-store")
			http.Error(rw, "Bad Gateway: could not reach preview server", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) recordStatus(code int) {
	if p.onProxyRequest != nil {
		p.onProxyRequest(statusClass(code))
	}
}

func (p *Proxy) isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(p.publicURL.Scheme, "https")
}

func (p *Proxy) workItemURL(workItemID string) string {
	u := p.publicURL
	u.Path = strings.TrimSuffix(u.Path, "/") + "/work/" + url.PathEscape(workItemID)
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (p *Proxy) renderStarting(w http.ResponseWriter, target Target) {
	data := startingPageData{
		Repo:        target.Repo,
		Branch:      target.Branch,
		PodName:     target.PodName,
		WorkItemURL: p.workItemURL(target.WorkItemID),
	}
	renderHTML(w, http.StatusOK, startingTmpl, data)
}

func (p *Proxy) renderEnded(w http.ResponseWriter, r *http.Request, target Target) {
	var newerURL string
	if p.latestActive != nil && target.WorkItemID != "" && target.Repo != "" {
		if newer, err := p.latestActive(r.Context(), target.WorkItemID, target.Repo); err == nil && newer.URL != "" && newer.PodName != target.PodName {
			newerURL = newer.URL
		}
	}
	reason := target.StopReason
	if reason == "" {
		if target.State == work.PreviewFailed {
			reason = "failed"
		} else {
			reason = "stopped"
		}
	}
	data := endedPageData{
		Repo:        target.Repo,
		Branch:      target.Branch,
		PodName:     target.PodName,
		State:       target.State,
		StopReason:  reason,
		NewerURL:    newerURL,
		WorkItemURL: p.workItemURL(target.WorkItemID),
	}
	renderHTML(w, http.StatusGone, endedTmpl, data)
}

func renderHTML(w http.ResponseWriter, status int, tmpl *template.Template, data any) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func scrubRequestCookies(in *http.Request, out http.Header) {
	out.Del("Cookie")
	cookies := in.Cookies()
	if len(cookies) == 0 {
		return
	}
	var kept []string
	for _, c := range cookies {
		if isFactoryCookie(c.Name) {
			continue
		}
		kept = append(kept, c.Name+"="+c.Value)
	}
	if len(kept) > 0 {
		out.Set("Cookie", strings.Join(kept, "; "))
	}
}

func stripFactoryHeaders(h http.Header) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-factory-") {
			h.Del(k)
		}
	}
}

func (p *Proxy) scrubAuthorization(h http.Header) {
	authVal := h.Get("Authorization")
	if authVal == "" {
		return
	}
	parts := strings.SplitN(authVal, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return
	}
	tok := strings.TrimSpace(parts[1])
	if strings.HasPrefix(tok, work.TokenPrefix) ||
		strings.HasPrefix(tok, work.CredentialPrefix) ||
		strings.HasPrefix(tok, work.ModelProxyPrefix) {
		h.Del("Authorization")
		return
	}
	if p.hasSharedToken {
		got := sha256.Sum256([]byte(tok))
		if subtle.ConstantTimeCompare(got[:], p.sharedTokenHash[:]) == 1 {
			h.Del("Authorization")
		}
	}
}

func scrubResponseCookies(h http.Header, previewHost string) {
	rawCookies := h.Values("Set-Cookie")
	if len(rawCookies) == 0 {
		return
	}
	kept := make([]string, 0, len(rawCookies))
	for _, raw := range rawCookies {
		c, err := http.ParseSetCookie(raw)
		if err != nil {
			continue
		}
		if isFactoryCookie(c.Name) {
			continue
		}
		if c.Domain != "" {
			cd := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c.Domain), "."))
			if cd != previewHost {
				continue
			}
			c.Domain = ""
			kept = append(kept, c.String())
			continue
		}
		kept = append(kept, raw)
	}
	h.Del("Set-Cookie")
	for _, v := range kept {
		h.Add("Set-Cookie", v)
	}
}

func isFactoryCookie(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "__host-factory_")
}

func isDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		if c == '-' && i > 0 && i < len(s)-1 {
			continue
		}
		return false
	}
	return true
}

func safeReturnTo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") {
		return "/"
	}
	return raw
}

func statusClass(code int) string {
	switch {
	case code >= 100 && code < 200:
		return "1xx"
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	default:
		return "5xx"
	}
}

func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, work.ErrNotFound)
}

func isUnauthorized(err error) bool {
	return errors.Is(err, ErrUnauthorized) || errors.Is(err, work.ErrPreviewSessionExpired)
}

type startingPageData struct {
	Repo        string
	Branch      string
	PodName     string
	WorkItemURL string
}

type endedPageData struct {
	Repo        string
	Branch      string
	PodName     string
	State       string
	StopReason  string
	NewerURL    string
	WorkItemURL string
}

var startingTmpl = template.Must(template.New("starting").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="3">
<title>Preview starting</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; max-width: 36rem; margin: 4rem auto; padding: 0 1.25rem; line-height: 1.5; color: #18181b; background: #fafafa; }
@media (prefers-color-scheme: dark) { body { color: #f4f4f5; background: #09090b; } a { color: #60a5fa; } code { background: #18181b; } }
code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; padding: 0.1em 0.35em; border-radius: 4px; background: #e4e4e7; }
a { color: #1d4ed8; }
</style>
</head>
<body>
<h1>Preview starting</h1>
<p>The preview server{{if .Repo}} for <code>{{.Repo}}</code>{{end}}{{if .Branch}} (branch <code>{{.Branch}}</code>){{end}} is still starting up. This page reloads every 3 seconds.</p>
<p><a href="{{.WorkItemURL}}">Open work item</a></p>
</body>
</html>
`))

var endedTmpl = template.Must(template.New("ended").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Preview ended</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; max-width: 36rem; margin: 4rem auto; padding: 0 1.25rem; line-height: 1.5; color: #18181b; background: #fafafa; }
@media (prefers-color-scheme: dark) { body { color: #f4f4f5; background: #09090b; } a { color: #60a5fa; } code { background: #18181b; } }
code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; padding: 0.1em 0.35em; border-radius: 4px; background: #e4e4e7; }
a { color: #1d4ed8; }
</style>
</head>
<body>
<h1>Preview ended</h1>
<p>This preview{{if .Repo}} for <code>{{.Repo}}</code>{{end}} is no longer running (state: <code>{{.State}}</code>, reason: <code>{{.StopReason}}</code>).</p>
{{if .NewerURL}}<p><a href="{{.NewerURL}}">Open the newer active preview</a></p>{{end}}
<p><a href="{{.WorkItemURL}}">View or restart the preview on the work item</a></p>
</body>
</html>
`))
