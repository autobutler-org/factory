// Package modelproxy proxies Anthropic model API requests on behalf of worker
// sandboxes (#81). A worker receives a per-sandbox token (fmp_...) at
// registration; the proxy verifies the token with Config.Authenticate (which
// checks that the worker is alive and currently holds a live lease on an
// implement, review, or fix step), strips the proxy token and incoming auth
// headers, injects the server's real Anthropic API key, and streams the
// upstream response back unbuffered.
//
// The package holds no SQL, no state rules, and no listener; internal/api
// mounts it outside /api/v1 and cmd/factory supplies Config.Authenticate and
// Config.APIKey.
package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

const (
	// DefaultUpstream is the Anthropic API base URL proxied to when
	// Config.Upstream is nil.
	DefaultUpstream = "https://api.anthropic.com"
	// DefaultPath is the URL prefix the proxy strips before forwarding to
	// Config.Upstream.
	DefaultPath = "/proxy/anthropic"
	// MaxBodyBytes caps model proxy request bodies (large prompt contexts).
	MaxBodyBytes = 32 << 20

	defaultResponseHeaderTimeout = 5 * time.Minute
)

// Principal identifies the worker sandbox whose proxy token was authenticated.
type Principal struct {
	WorkerID   string
	SandboxKey string
	PodIP      string
}

// Config holds the settings for the model API proxy.
type Config struct {
	// Upstream is the base URL of the Anthropic API. Nil defaults to
	// DefaultUpstream.
	Upstream *url.URL
	// Prefix is the request path prefix stripped before forwarding. Empty
	// defaults to DefaultPath.
	Prefix string
	// APIKey is the real Anthropic API key injected on upstream requests.
	// Required.
	APIKey string
	// Authenticate verifies a presented fmp_... token and returns its worker
	// principal. Required.
	Authenticate func(ctx context.Context, token string) (Principal, error)
	// Logger logs proxy errors and requests. Nil discards logs.
	Logger *slog.Logger
	// Transport overrides the upstream HTTP round tripper, for tests. Nil uses
	// a cloned http.DefaultTransport with a 5-minute ResponseHeaderTimeout and
	// no total request timeout.
	Transport http.RoundTripper
}

// New constructs an HTTP handler that authenticates per-sandbox proxy tokens
// and forwards requests to Config.Upstream with Config.APIKey.
func New(cfg Config) (http.Handler, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("modelproxy: API key is required")
	}
	if cfg.Authenticate == nil {
		return nil, errors.New("modelproxy: Authenticate function is required")
	}
	upstream := cfg.Upstream
	if upstream == nil {
		var err error
		upstream, err = url.Parse(DefaultUpstream)
		if err != nil {
			return nil, fmt.Errorf("modelproxy: parse default upstream: %w", err)
		}
	}
	if upstream.Scheme == "" || upstream.Host == "" {
		return nil, fmt.Errorf("modelproxy: upstream %q must include scheme and host", upstream.String())
	}
	prefix := strings.TrimSuffix(cfg.Prefix, "/")
	if prefix == "" {
		prefix = DefaultPath
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	transport := cfg.Transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = defaultResponseHeaderTimeout
		transport = t
	}

	upstreamCopy := *upstream
	apiKey := cfg.APIKey

	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&upstreamCopy)
			stripped := strings.TrimPrefix(pr.In.URL.Path, prefix)
			if stripped == "" {
				stripped = "/"
			}
			pr.Out.URL.Path = singleJoiningSlash(upstreamCopy.Path, stripped)
			if pr.In.URL.RawPath != "" {
				rawStripped := strings.TrimPrefix(pr.In.URL.RawPath, prefix)
				if rawStripped == "" {
					rawStripped = "/"
				}
				pr.Out.URL.RawPath = singleJoiningSlash(upstreamCopy.EscapedPath(), rawStripped)
			} else {
				pr.Out.URL.RawPath = ""
			}
			pr.Out.Host = upstreamCopy.Host

			for _, h := range []string{
				"X-Api-Key",
				"Authorization",
				"Cookie",
				"X-Forwarded-For",
				"X-Forwarded-Host",
				"X-Forwarded-Proto",
			} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set("X-Api-Key", apiKey)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.WarnContext(r.Context(), "model proxy upstream error", "method", r.Method, "path", r.URL.Path, "err", err)
			writeError(w, http.StatusBadGateway, "bad_gateway", "upstream model API request failed")
		},
	}

	return &handler{
		authenticate: cfg.Authenticate,
		logger:       logger,
		proxy:        rp,
	}, nil
}

type handler struct {
	authenticate func(ctx context.Context, token string) (Principal, error)
	logger       *slog.Logger
	proxy        *httputil.ReverseProxy
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := extractToken(r)
	if !strings.HasPrefix(token, work.ModelProxyPrefix) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "a per-sandbox model proxy token is required")
		return
	}
	p, err := h.authenticate(r.Context(), token)
	if err != nil {
		if !errors.Is(err, work.ErrNotFound) {
			h.logger.ErrorContext(r.Context(), "model proxy authentication failed", "err", err)
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "the model proxy token is unknown, revoked, or no session step is currently running")
		return
	}
	// Clear the per-request write deadline so long SSE streams outlive
	// http.Server.WriteTimeout.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.logger.WarnContext(r.Context(), "model proxy could not clear write deadline", "worker_id", p.WorkerID, "err", err)
	}
	h.logger.DebugContext(r.Context(), "model proxy forwarding request", "worker_id", p.WorkerID, "sandbox_key", p.SandboxKey, "method", r.Method, "path", r.URL.Path)
	h.proxy.ServeHTTP(w, r)
}

func extractToken(r *http.Request) string {
	if key := r.Header.Get("X-Api-Key"); key != "" {
		return key
	}
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return bearer
	}
	return ""
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}
