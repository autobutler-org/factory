// Package api is factory's HTTP JSON API: /healthz, /readyz and the versioned
// routes under /api/v1, including read-only views of a work item's worker
// sandboxes and their logs through Config.Sandboxes, live preview tracking and
// control (/api/v1/work/{id}/previews and worker-only /api/v1/steps/{id}/preview),
// and the gate output
// kept for a step, which the step's worker uploads (PUT, the one body
// allowed past MaxBodyBytes). POST /webhooks/{source} takes a delivery for one of
// Config.Adapters, authenticated by its signature rather than the token, and
// runs it through the guards and the work service (see webhook);
// GET /api/v1/adapters/deliveries lists stored delivery metadata and configured
// adapter sources, and POST /api/v1/adapters/{source}/deliveries/{id}/replay
// applies a stored one again. POST /api/v1/work and /api/v1/work:batch are the API input adapter
// (#18): by value, or by reference to a tracker's item, which one of
// Config.Resolvers reads. Each call is recorded the same way, under source
// "api", with the enqueued source and repos checked against any limits on
// the caller's API token and Config.RepoOwners; so are
// POST /api/v1/deployments and /api/v1/change-failures, which record a
// production deployment or a change failure for the delivery metrics (#23),
// which GET /api/v1/metrics/dora reports.
// Every other
// path goes to Config.UI, the web UI, when one is set. Handlers only decode the request, call the work service, and
// encode the result; they hold no SQL and no state rules.
//
// Every error has one shape, {"error": {"code", "message", "request_id", ...}},
// with a stable machine-readable code. The package also adds request IDs,
// access logs and a request body limit, and authenticates and authorizes
// every /api/v1 request: a person or script's credential (an API token, the
// shared token, the bootstrap admin, or with Config.SignIn a sign-in
// session's cookie, whose writes also carry a CSRF token, or an ID token
// `factory login` obtained, sent as a bearer token) resolves to an
// auth.Principal, each
// route requires one scope (routes), and changes are recorded in
// work_events as that principal. It manages API tokens for admins
// (/api/v1/tokens) through the work service, and with Config.SignIn serves
// the OIDC sign-in routes /auth/login, /auth/callback and /auth/logout.
// GET /auth/cli tells `factory login` which issuer and client to use. It
// bridges admins' exec sessions into a worker's sandbox over a WebSocket
// (exec.go, #12).
//
// With Config.IdentifyWorker set (workload identity, #15), a cluster worker
// registers with its pod's projected ServiceAccount token and gets a
// credential bound to its worker and sandbox key. That credential reaches
// only the worker protocol routes, only for its own worker and chain, and
// neither the shared token, an API token nor a session may act as a worker.
// Config.ExcludeWorkerRoutes leaves worker-only routes (including the model
// proxy) unmounted and hides readiness error details on a public listener.
// Config.TrustedProxies names reverse proxies whose X-Forwarded-For and
// X-Forwarded-Proto headers are honored for sign-in rate limiting, HSTS and
// HTTP-to-HTTPS redirects when Config.PublicURL uses https. With
// Config.ModelProxy set (#81), the handler is mounted at Config.ModelProxyPath
// (default /proxy/anthropic/) outside /api/v1 (unless ExcludeWorkerRoutes is
// true), and pod registration returns the pod's per-sandbox model proxy token
// (fmp_...), which is refused on every /api/v1 route. With Config.PreviewProxy
// set (#29), requests whose Host matches <pod>.<PreviewProxy.Domain()> are
// dispatched directly to PreviewProxy without reaching /api/v1, /webhooks, or
// the factory UI, and GET /auth/preview mints single-use callback codes for
// authorized users. The package does not listen or manage the server's
// lifetime; cmd/factory does.
package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/doctor"
	"github.com/autobutler-org/factory/internal/lease"
	"github.com/autobutler-org/factory/internal/modelproxy"
	"github.com/autobutler-org/factory/internal/previewproxy"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/work"
)

// MaxBodyBytes caps every request body except a step output upload
// (work.MaxStepOutputBytes) and a model proxy request
// (modelproxy.MaxBodyBytes).
const MaxBodyBytes = 1 << 20

// Config is what the API needs.
type Config struct {
	Work *work.Service
	// Ready reports whether the server can serve: the database is reachable
	// and migrated. /readyz returns its error.
	Ready func(context.Context) error
	// Token is the shared token, the bootstrap admin (principal
	// shared-token). When it or SignIn is set, authentication is on and
	// every /api/v1 route needs a credential. When both are empty, a
	// request without an API token acts as the local admin (principal
	// local); cmd/factory allows that on loopback, or with
	// --allow-unauthenticated.
	Token  string
	Logger *slog.Logger
	// MintToken mints a code host token for one repository. Nil means no
	// GitHub App is configured, and codehost-token requests get 503.
	MintToken func(ctx context.Context, repo string) (codehost.Token, error)
	// CommitIdentity is who workers commit as, sent beside each code host
	// token. Nil, or a failed lookup, sends none, and the worker commits as
	// its built-in factory identity.
	CommitIdentity func(ctx context.Context) (codehost.Identity, error)
	// Version is the server's version, which GET /api/v1/admin/doctor
	// reports so a client can compare it with its own.
	Version string
	// Doctor runs the server-side checks GET /api/v1/admin/doctor reports.
	// Nil reports none.
	Doctor func(context.Context) []doctor.Result
	// UI, when set, serves every path outside /api/v1, /healthz and /readyz,
	// without the token: the web UI asks for the token itself. Nil answers
	// those paths with a JSON 404.
	UI http.Handler
	// IdentifyWorker, when set, turns workload identity on: it verifies a
	// worker pod's projected ServiceAccount token (sandbox.Jobs.Identify)
	// when the worker registers. Nil leaves workers on Token, for a worker
	// outside Kubernetes against a server without the launcher.
	IdentifyWorker func(ctx context.Context, token string) (sandbox.Identity, error)
	// SignIn, when set, turns on OIDC sign-in for people: /auth/login,
	// /auth/callback and /auth/logout, and a session cookie accepted on
	// /api/v1, with a CSRF token on writes. Nil leaves only bearer tokens.
	SignIn *signin.Provider
	// Sandboxes is the runtime the launcher starts worker sandboxes with,
	// read for the sandbox routes. Nil means the launcher is off, and those
	// routes get 503.
	Sandboxes sandbox.Runtime
	// Adapters are the input adapters POST /webhooks/{source} serves, one
	// per source. Their deliveries need no token: each adapter checks its
	// source's signature.
	Adapters []adapters.Adapter
	// WebhookRate is how many deliveries a minute each source may send;
	// zero means adapters.DefaultRate.
	WebhookRate int
	// Resolvers read an item from its tracker for an enqueue by reference
	// ({"ref": "<url>"}), each for its own source. None refuses every
	// reference.
	Resolvers []adapters.Resolver
	// RepoOwners are the repository owners (organizations or users) the
	// factory takes work for, matched without regard to case: every entry
	// of an enqueued item's repos must be owned by one. Empty checks none.
	RepoOwners []string
	// TrustedProxies are the reverse proxy CIDRs whose X-Forwarded-For and
	// X-Forwarded-Proto headers this handler trusts. Empty trusts none.
	TrustedProxies []netip.Prefix
	// PublicURL is the URL people reach the factory at. When its scheme is
	// https, HTTPS responses set Strict-Transport-Security and trusted
	// forwarded HTTP requests redirect with 308 Permanent Redirect to its
	// host.
	PublicURL *url.URL
	// ExcludeWorkerRoutes, when true, leaves worker-only protocol routes
	// and the model proxy route unmounted (404), refuses worker credentials
	// and pod registration on this listener, and returns a generic message
	// on /readyz errors.
	ExcludeWorkerRoutes bool
	// ModelProxy, when set, is mounted at ModelProxyPath (default
	// /proxy/anthropic/) outside /api/v1 authentication (unless
	// ExcludeWorkerRoutes is true), and pod registration includes the
	// worker's per-sandbox model proxy token.
	ModelProxy http.Handler
	// ModelProxyPath is the URL prefix where ModelProxy is mounted. Empty
	// defaults to modelproxy.DefaultPath (/proxy/anthropic).
	ModelProxyPath string
	// PreviewDomain is the base domain for live preview URLs (for example
	// "preview.factory.example.com"). Empty leaves preview URLs blank.
	PreviewDomain string
	// PreviewProxy, when set, handles requests whose Host matches
	// <pod>.<PreviewProxy.Domain()>, isolating preview traffic from /api/v1,
	// /webhooks, and the factory UI (#29).
	PreviewProxy *previewproxy.Proxy
	// PreviewMaxRequestBytes overrides the request body size limit for preview
	// host requests. Zero uses PreviewProxy.MaxRequestBytes().
	PreviewMaxRequestBytes int64
}

type ctxKey struct{}

var safeRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// New returns the API's handler.
func New(cfg Config) http.Handler {
	h := handlers{
		cfg: cfg, adapters: map[string]adapters.Adapter{}, limiter: signin.NewLimiter(signInRate),
		webhookLimiter: adapters.NewLimiter(cmp.Or(cfg.WebhookRate, adapters.DefaultRate)),
	}
	for _, a := range cfg.Adapters {
		h.adapters[a.Source()] = a
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", h.readyz)
	mux.HandleFunc("POST /webhooks/{source}", h.webhook)
	if cfg.ModelProxy != nil && !cfg.ExcludeWorkerRoutes {
		mux.Handle(h.modelProxyPath()+"/", cfg.ModelProxy)
	}
	if cfg.UI != nil {
		mux.Handle("/", cfg.UI)
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, http.StatusNotFound, "not_found", "no route for "+r.Method+" "+r.URL.Path, nil)
		})
	}

	v1 := http.NewServeMux()
	for _, rt := range h.routes() {
		if cfg.ExcludeWorkerRoutes && rt.workerOnly {
			continue
		}
		v1.Handle(rt.pattern, h.require(rt.scope, rt.handler))
	}
	// Every principal may ask who it is; it needs no scope.
	v1.HandleFunc("GET /api/v1/me", h.me)
	v1.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, http.StatusNotFound, "not_found", "no route for "+r.Method+" "+r.URL.Path, nil)
	})

	// The only routes a worker credential reaches.
	workers := http.NewServeMux()
	workers.HandleFunc("POST /api/v1/workers/{id}/heartbeat", h.heartbeat)
	workers.HandleFunc("POST /api/v1/workers/{id}/claim", h.claimStep)
	workers.HandleFunc("POST /api/v1/steps/{id}/stage", h.stepStage)
	workers.HandleFunc("POST /api/v1/steps/{id}/result", h.stepResult)
	workers.HandleFunc("POST /api/v1/steps/{id}/release", h.stepRelease)
	workers.HandleFunc("POST /api/v1/steps/{id}/preview", h.reportPreview)
	workers.HandleFunc("PUT /api/v1/steps/{id}/output", h.putStepOutput)
	workers.HandleFunc("POST /api/v1/work/{id}/codehost-token", h.codehostToken)
	workers.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, http.StatusForbidden, "forbidden", "a worker credential may only heartbeat, claim, report on its own steps, "+
			"upload their gate output, and get code host tokens for them; "+r.Method+" "+r.URL.Path+" is not one of those", nil)
	})
	mux.Handle("/api/v1/", h.authenticate(v1, workers))
	mux.HandleFunc("GET /auth/cli", h.cliClient)
	mux.HandleFunc("GET /auth/preview", h.authPreview)
	if cfg.SignIn != nil {
		mux.HandleFunc("GET /auth/login", h.login)
		mux.HandleFunc("GET /auth/callback", h.callback)
		mux.HandleFunc("POST /auth/logout", h.logout)
	}

	var root http.Handler = mux
	if cfg.PreviewProxy != nil {
		root = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := cfg.PreviewProxy.HostPod(r.Host); ok {
				cfg.PreviewProxy.ServeHTTP(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	return h.observe(root)
}

type handlers struct {
	cfg            Config
	adapters       map[string]adapters.Adapter
	webhookLimiter *adapters.Limiter
	limiter        *signin.Limiter
}

func (h handlers) modelProxyPath() string {
	return strings.TrimSuffix(cmp.Or(h.cfg.ModelProxyPath, modelproxy.DefaultPath), "/")
}

func (h handlers) isPreviewHost(r *http.Request) bool {
	if h.cfg.PreviewProxy == nil {
		return false
	}
	_, ok := h.cfg.PreviewProxy.HostPod(r.Host)
	return ok
}

func (h handlers) previewDomain() string {
	if h.cfg.PreviewProxy != nil {
		return h.cfg.PreviewProxy.Domain()
	}
	return strings.Trim(strings.TrimSpace(h.cfg.PreviewDomain), ".")
}

// route is one /api/v1 route and the scope, its endpoint class, a person or
// script needs to call it (docs/api.md). workerOnly routes are left unmounted
// when Config.ExcludeWorkerRoutes is true.
type route struct {
	pattern    string
	scope      auth.Scope
	handler    http.HandlerFunc
	workerOnly bool
}

// routes is every /api/v1 route people and scripts reach. Reads need
// work:read; creating work, work:enqueue; changing it, work:write; managing
// tokens, stealing work and exec sessions, admin.
func (h handlers) routes() []route {
	read, enqueue, write, admin := auth.ScopeRead, auth.ScopeEnqueue, auth.ScopeWrite, auth.ScopeAdmin
	return []route{
		{pattern: "GET /api/v1/work", scope: read, handler: h.listWork},
		{pattern: "POST /api/v1/work", scope: enqueue, handler: h.enqueue},
		{pattern: "POST /api/v1/work:batch", scope: enqueue, handler: h.enqueueBatch},
		{pattern: "GET /api/v1/work/{id}", scope: read, handler: h.getWork},
		{pattern: "PATCH /api/v1/work/{id}", scope: write, handler: h.patchWork},
		{pattern: "POST /api/v1/work/{id}/transitions", scope: write, handler: h.transition},
		{pattern: "GET /api/v1/work/{id}/events", scope: read, handler: h.events},
		{pattern: "GET /api/v1/work/{id}/outputs", scope: read, handler: h.outputs},
		{pattern: "PUT /api/v1/work/{id}/dependencies/{blocked_by_id}", scope: write, handler: h.putDependency},
		{pattern: "DELETE /api/v1/work/{id}/dependencies/{blocked_by_id}", scope: write, handler: h.deleteDependency},
		{pattern: "POST /api/v1/work/{id}/claim", scope: write, handler: h.claimItem},
		{pattern: "POST /api/v1/work/{id}/release", scope: write, handler: h.release},
		{pattern: "POST /api/v1/work/{id}/steal", scope: admin, handler: h.steal},
		{pattern: "GET /api/v1/work/{id}/exec", scope: admin, handler: h.exec},
		{pattern: "POST /api/v1/work/{id}/stage", scope: write, handler: h.stage},
		{pattern: "POST /api/v1/work/{id}/result", scope: write, handler: h.result},
		{pattern: "POST /api/v1/work/{id}/outputs", scope: write, handler: h.recordOutput},
		{pattern: "POST /api/v1/work/{id}/codehost-token", scope: write, handler: h.codehostToken, workerOnly: true},
		{pattern: "POST /api/v1/workers", scope: write, handler: h.registerWorker, workerOnly: true},
		{pattern: "GET /api/v1/workers", scope: read, handler: h.listWorkers},
		{pattern: "GET /api/v1/status", scope: read, handler: h.status},
		{pattern: "GET /api/v1/admin/doctor", scope: read, handler: h.doctor},
		{pattern: "POST /api/v1/workers/{id}/heartbeat", scope: write, handler: h.heartbeat, workerOnly: true},
		{pattern: "POST /api/v1/workers/{id}/claim", scope: write, handler: h.claimStep, workerOnly: true},
		{pattern: "GET /api/v1/work/{id}/graph", scope: read, handler: h.graph},
		{pattern: "GET /api/v1/work/{id}/sandboxes", scope: read, handler: h.listSandboxes},
		{pattern: "GET /api/v1/work/{id}/sandboxes/{name}/logs", scope: read, handler: h.sandboxLogs},
		{pattern: "GET /api/v1/work/{id}/previews", scope: read, handler: h.listPreviews},
		{pattern: "POST /api/v1/work/{id}/previews/start", scope: write, handler: h.startPreview},
		{pattern: "POST /api/v1/work/{id}/previews/stop", scope: write, handler: h.stopPreview},
		{pattern: "POST /api/v1/work/{id}/replan", scope: write, handler: h.replan},
		{pattern: "GET /api/v1/adapters/deliveries", scope: read, handler: h.listDeliveries},
		{pattern: "POST /api/v1/adapters/{source}/deliveries/{id}/replay", scope: write, handler: h.replay},
		{pattern: "POST /api/v1/deployments", scope: write, handler: h.recordDeployment},
		{pattern: "POST /api/v1/change-failures", scope: write, handler: h.recordFailure},
		{pattern: "GET /api/v1/metrics/dora", scope: read, handler: h.doraMetrics},
		{pattern: "POST /api/v1/steps/{id}/stage", scope: write, handler: h.stepStage, workerOnly: true},
		{pattern: "POST /api/v1/steps/{id}/result", scope: write, handler: h.stepResult, workerOnly: true},
		{pattern: "POST /api/v1/steps/{id}/release", scope: write, handler: h.stepRelease, workerOnly: true},
		{pattern: "POST /api/v1/steps/{id}/preview", scope: write, handler: h.reportPreview, workerOnly: true},
		{pattern: "POST /api/v1/steps/{id}/complete", scope: write, handler: h.completeWait},
		{pattern: "PUT /api/v1/steps/{id}/output", scope: write, handler: h.putStepOutput, workerOnly: true},
		{pattern: "GET /api/v1/steps/{id}/output", scope: read, handler: h.stepOutput},
		{pattern: "POST /api/v1/tokens", scope: admin, handler: h.createToken},
		{pattern: "GET /api/v1/tokens", scope: admin, handler: h.listTokens},
		{pattern: "DELETE /api/v1/tokens/{name}", scope: admin, handler: h.revokeToken},
	}
}

// observe assigns a request ID, sets security headers, redirects trusted
// forwarded HTTP requests when an https PublicURL is configured, limits the
// body, and writes an access log.
func (h handlers) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-ID")
		if !safeRequestID.MatchString(id) {
			raw := make([]byte, 8)
			_, _ = rand.Read(raw)
			id = hex.EncodeToString(raw)
		}
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, id))
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		isPreview := h.isPreviewHost(r)
		if h.cfg.PublicURL != nil && h.cfg.PublicURL.Scheme == "https" {
			switch {
			case h.isHTTPS(r):
				w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			case h.isTrustedPeer(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "http") &&
				(isPreview || (r.URL.Path != "/healthz" && r.URL.Path != "/readyz")):
				targetHost := h.cfg.PublicURL.Host
				if isPreview {
					targetHost = r.Host
				}
				http.Redirect(rec, r, "https://"+targetHost+r.URL.RequestURI(), http.StatusPermanentRedirect)
				h.logRequest(r, id, rec, start)
				return
			}
		}
		limit := int64(MaxBodyBytes)
		switch {
		case isPreview:
			limit = cmp.Or(h.cfg.PreviewMaxRequestBytes, h.cfg.PreviewProxy.MaxRequestBytes())
		case !h.cfg.ExcludeWorkerRoutes && isStepOutputUpload(r):
			limit = work.MaxStepOutputBytes
		case !h.cfg.ExcludeWorkerRoutes && h.cfg.ModelProxy != nil && strings.HasPrefix(r.URL.Path, h.modelProxyPath()+"/"):
			limit = modelproxy.MaxBodyBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(rec, r)
		h.logRequest(r, id, rec, start)
	})
}

func (h handlers) logRequest(r *http.Request, id string, rec *recorder, start time.Time) {
	h.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "request",
		slog.String("request_id", id),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", rec.status),
		slog.Int("bytes", rec.bytes),
		slog.Duration("duration", time.Since(start)),
		slog.String("remote", r.RemoteAddr),
	)
}

func (h handlers) isTrustedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range h.cfg.TrustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (h handlers) isTrustedPeer(r *http.Request) bool {
	if len(h.cfg.TrustedProxies) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(peerHost(r.RemoteAddr))
	if err != nil {
		return false
	}
	return h.isTrustedAddr(addr)
}

func (h handlers) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return h.isTrustedPeer(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func peerHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection, which an exec
// session's WebSocket upgrade hijacks.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// authenticate sends a request to people, with the auth.Principal its
// credential resolves to, or, for a worker credential, to workers. A bearer
// token is, by its shape: a worker credential (work.CredentialPrefix, with
// workload identity on), an API token (work.TokenPrefix), the shared token,
// or, on POST /api/v1/workers with workload identity on, a pod's
// ServiceAccount token. The shared token is compared after hashing both
// sides, so the comparison takes the same time whatever the length. With no
// shared token configured (a loopback server, which cmd/factory enforces)
// a request without an API token acts as the local admin.
func (h handlers) authenticate(people, workers http.Handler) http.Handler {
	want := sha256.Sum256([]byte(h.cfg.Token))
	identity := h.cfg.IdentifyWorker != nil && !h.cfg.ExcludeWorkerRoutes
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		hasBearer = hasBearer && presented != ""
		got := sha256.Sum256([]byte(presented))
		shared := h.cfg.Token != "" && hasBearer && subtle.ConstantTimeCompare(got[:], want[:]) == 1
		switch {
		case hasBearer && strings.HasPrefix(presented, work.ModelProxyPrefix):
			h.unauthorized(w, r, `, error="invalid_token"`, "a model proxy token is valid only on the model proxy route, not /api/v1")
		case identity && hasBearer && strings.HasPrefix(presented, work.CredentialPrefix):
			p, err := h.cfg.Work.WorkerByCredential(r.Context(), presented)
			if errors.Is(err, work.ErrNotFound) {
				writeError(w, r, http.StatusUnauthorized, "unauthorized", "the worker credential is unknown, was replaced by a newer pod's, "+
					"or its worker was marked gone. A worker registers once per pod: let this sandbox end and the launcher start a new one", nil)
				return
			}
			if err != nil {
				h.fail(w, r, err)
				return
			}
			workers.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
		case shared:
			people.ServeHTTP(w, withCaller(r, sharedPrincipal(), "shared", ""))
		case hasBearer && strings.HasPrefix(presented, work.TokenPrefix):
			p, err := h.cfg.Work.TokenPrincipal(r.Context(), presented)
			if err != nil {
				h.refuseToken(w, r, err)
				return
			}
			people.ServeHTTP(w, withCaller(r, p, "token", ""))
		case identity && hasBearer && r.Method == http.MethodPost && r.URL.Path == "/api/v1/workers":
			h.registerPod(w, r, presented)
		case hasBearer && h.cfg.SignIn != nil && isJWT(presented):
			h.idToken(w, r, presented, people)
		case !hasBearer && h.cfg.SignIn != nil && hasCookie(r, sessionCookie):
			h.session(w, r, people)
		case h.cfg.Token == "" && h.cfg.SignIn == nil:
			people.ServeHTTP(w, withCaller(r, localPrincipal(), "local", ""))
		default:
			msg := "send an API token as \"Authorization: Bearer <token>\": one an admin created with 'factory tokens create', or the server's FACTORY_API_TOKEN"
			if h.cfg.SignIn != nil {
				msg = "sign in at /auth/login, or " + msg
			}
			h.unauthorized(w, r, "", msg)
		}
	})
}

// refuseToken answers an API token the server refused, saying how to get a
// working one. It never echoes the token.
func (h handlers) refuseToken(w http.ResponseWriter, r *http.Request, err error) {
	var msg string
	switch {
	case errors.Is(err, work.ErrTokenMalformed):
		msg = err.Error()
	case errors.Is(err, work.ErrNotFound):
		msg = "the server does not know this API token: check that it was copied whole, or ask an admin for a new one ('factory tokens create')"
	case errors.Is(err, work.ErrTokenRevoked), errors.Is(err, work.ErrTokenExpired):
		msg = err.Error() + ". Ask an admin for a new one ('factory tokens create')"
	default:
		h.fail(w, r, err)
		return
	}
	h.unauthorized(w, r, `, error="invalid_token"`, msg)
}

// unauthorized answers 401 with msg, and where people sign in when sign-in
// is on.
func (h handlers) unauthorized(w http.ResponseWriter, r *http.Request, challenge, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="factory"`+challenge)
	var extra map[string]any
	if h.cfg.SignIn != nil {
		extra = map[string]any{"sign_in_url": loginPath}
	}
	writeError(w, r, http.StatusUnauthorized, "unauthorized", msg, extra)
}

// The principals that are not API tokens. The shared token is the bootstrap
// admin: it creates the first API tokens, and works until sign-in (#15)
// replaces it. A server with no shared token is loopback only, and whoever
// reaches it is the local admin.
func sharedPrincipal() auth.Principal {
	return auth.Principal{Name: "shared-token", Scopes: auth.Admin.Scopes()}
}

func localPrincipal() auth.Principal {
	return auth.Principal{Name: "local", Scopes: auth.Admin.Scopes()}
}

type callerKey struct{}

// authenticated is a person or script a request authenticated as, how
// (via: session, token, shared or local), and, for a session, the CSRF
// token its writes carry.
type authenticated struct {
	auth.Principal
	via, csrf string
}

func withCaller(r *http.Request, p auth.Principal, via, csrf string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, authenticated{p, via, csrf}))
}

// caller is the person or script a request authenticated as; the zero
// Principal, which may do nothing, for one that did not.
func caller(r *http.Request) auth.Principal { return ctxCaller(r.Context()) }

// ctxCaller is caller for code that has only the request's context.
func ctxCaller(ctx context.Context) auth.Principal {
	a, _ := ctx.Value(callerKey{}).(authenticated)
	return a.Principal
}

// checkTokenLimits enforces an API token's optional source and repository
// restrictions against the caller in ctx.
func (h handlers) checkTokenLimits(ctx context.Context, source string, repos []string) error {
	p := ctxCaller(ctx)
	if !p.AllowsSource(source) {
		if h.cfg.Logger != nil {
			h.cfg.Logger.WarnContext(ctx, "refused: source not allowed", "principal", p.Name, "source", source, "allowed_sources", p.Sources)
		}
		if source == "" {
			return fmt.Errorf("%w: %s requires a source (allowed sources: %s)", errForbidden, p.Name, strings.Join(p.Sources, ", "))
		}
		return fmt.Errorf("%w: source %q is not allowed by %s (allowed sources: %s)", errForbidden, source, p.Name, strings.Join(p.Sources, ", "))
	}
	if bad, ok := p.AllowsRepos(repos); !ok {
		if h.cfg.Logger != nil {
			h.cfg.Logger.WarnContext(ctx, "refused: repo not allowed", "principal", p.Name, "repo", bad, "allowed_repos", p.Repos)
		}
		if bad == "" {
			return fmt.Errorf("%w: %s requires a repository (allowed repos: %s)", errForbidden, p.Name, strings.Join(p.Repos, ", "))
		}
		return fmt.Errorf("%w: repository %q is not allowed by %s (allowed repos: %s)", errForbidden, bad, p.Name, strings.Join(p.Repos, ", "))
	}
	return nil
}

// require lets the request through only when its caller holds scope.
func (h handlers) require(scope auth.Scope, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := caller(r)
		if !p.Allows(scope) {
			h.cfg.Logger.WarnContext(r.Context(), "refused: insufficient scope", "principal", p.Name, "method", r.Method,
				"path", r.URL.Path, "required_scope", scope)
			writeError(w, r, http.StatusForbidden, "insufficient_scope", fmt.Sprintf("%s %s needs the %s scope, which %s does not hold. "+
				"Ask an admin for a token that does ('factory tokens create --scopes %s', or a role that includes it)", r.Method, r.URL.Path, scope, p.Name, scope),
				map[string]any{"required_scope": scope})
			return
		}
		next(w, r)
	}
}

// actor is who a change made through the API is recorded as in work_events.
func actor(r *http.Request) work.Actor { return ctxActor(r.Context()) }

// ctxActor is actor for code that has only the request's context, such as
// enqueueing an item from a stored delivery: a replay records the replayer.
func ctxActor(ctx context.Context) work.Actor {
	a, _ := ctx.Value(callerKey{}).(authenticated)
	return work.Actor{Kind: work.ActorUser, ID: a.Name}
}

type principalKey struct{}

// actAs reports whether the caller may act as the worker workerID, and
// answers the request when it may not. A worker credential acts only as its
// own worker. Without one, the caller holds the shared token (or the server
// has none), which acts as any worker unless workload identity is on.
func (h handlers) actAs(w http.ResponseWriter, r *http.Request, workerID string) bool {
	if p, ok := r.Context().Value(principalKey{}).(work.WorkerPrincipal); ok {
		if workerID == p.ID {
			return true
		}
		writeError(w, r, http.StatusForbidden, "forbidden", fmt.Sprintf("this credential is worker %s's; it cannot act for worker %q", p.ID, workerID), nil)
		return false
	}
	if h.cfg.IdentifyWorker == nil {
		return true
	}
	writeError(w, r, http.StatusForbidden, "workload_identity_required", "the shared API token cannot act as a worker while the launcher is on: "+
		"a worker in the cluster registers with its pod's projected ServiceAccount token ("+sandbox.TokenPath+"). "+
		"To run a worker outside Kubernetes, point it at a server without --launcher", nil)
	return false
}

// doctor is GET /api/v1/admin/doctor: the server's version and its checks.
// A failing check is still a 200; the checks are the answer.
func (h handlers) doctor(w http.ResponseWriter, r *http.Request) {
	checks := []doctor.Result{}
	if h.cfg.Doctor != nil {
		checks = append(checks, h.cfg.Doctor(r.Context())...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": h.cfg.Version, "checks": checks})
}

func (h handlers) readyz(w http.ResponseWriter, r *http.Request) {
	if err := h.cfg.Ready(r.Context()); err != nil {
		msg := err.Error()
		if h.cfg.ExcludeWorkerRoutes {
			h.cfg.Logger.WarnContext(r.Context(), "readiness check failed", "err", err)
			msg = "not ready"
		}
		writeError(w, r, http.StatusServiceUnavailable, "not_ready", msg, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, extra map[string]any) {
	body := map[string]any{"code": code, "message": message}
	if id, ok := r.Context().Value(ctxKey{}).(string); ok {
		body["request_id"] = id
	}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, status, map[string]any{"error": body})
}

// fail answers a service error with its status and code. An error with no
// status of its own is logged and answered as internal.
func (h handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message, extra := classify(err)
	if status == http.StatusInternalServerError {
		h.cfg.Logger.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "err", err)
	}
	writeError(w, r, status, code, message, extra)
}

// classify maps a service error to its status, code, message and extra
// fields.
func classify(err error) (status int, code, message string, extra map[string]any) {
	var te *work.TransitionError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &te):
		return http.StatusConflict, "illegal_transition", err.Error(), map[string]any{"current_state": te.From, "allowed": te.Allowed}
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body is larger than %d bytes", tooLarge.Limit), nil
	}
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{errMalformed, http.StatusBadRequest, "malformed_request"},
		{errForbidden, http.StatusForbidden, "forbidden"},
		{work.ErrInvalid, http.StatusUnprocessableEntity, "invalid_request"},
		{work.ErrNotFound, http.StatusNotFound, "not_found"},
		{work.ErrUnfinishedDependencies, http.StatusConflict, "unfinished_dependencies"},
		{work.ErrOutputsPending, http.StatusConflict, "outputs_pending"},
		{work.ErrNoOutputs, http.StatusConflict, "no_outputs"},
		{lease.ErrNotClaimant, http.StatusConflict, "not_claimant"},
		{lease.ErrExpired, http.StatusConflict, "lease_expired"},
		{work.ErrWorkerNotActive, http.StatusConflict, "worker_not_active"},
		{work.ErrNotWaiting, http.StatusConflict, "not_waiting"},
		{work.ErrNoSandbox, http.StatusConflict, "no_sandbox"},
		{work.ErrNotStealable, http.StatusConflict, "not_stealable"},
		{work.ErrNotReplannable, http.StatusConflict, "not_replannable"},
		{work.ErrOutputConflict, http.StatusConflict, "output_conflict"},
		{work.ErrConfigUnavailable, http.StatusServiceUnavailable, "config_unavailable"},
		{work.ErrAlreadyRegistered, http.StatusConflict, "already_registered"},
		{work.ErrRepoNotAllowed, http.StatusForbidden, "repo_not_allowed"},
		{adapters.ErrSourceUnavailable, http.StatusBadGateway, "source_unavailable"},
	} {
		if errors.Is(err, c.err) {
			return c.status, c.code, err.Error(), nil
		}
	}
	return http.StatusInternalServerError, "internal", "internal error; the server log has the details", nil
}

var (
	errMalformed = errors.New("malformed request body")
	errForbidden = errors.New("forbidden")
)

// decode reads a JSON body into v, refusing unknown fields and trailing data.
func decode(r *http.Request, v any) error { return decodeJSON(r.Body, v) }

// decodeJSON reads one JSON object from rd into v, refusing unknown fields
// and trailing data.
func decodeJSON(rd io.Reader, v any) error {
	dec := json.NewDecoder(rd)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return err
		}
		return fmt.Errorf("%w: %w", errMalformed, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: unexpected data after the JSON object", errMalformed)
	}
	return nil
}
