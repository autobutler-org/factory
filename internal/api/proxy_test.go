package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/work"
)

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTrustedProxyClientAddr(t *testing.T) {
	trusted := []netip.Prefix{mustPrefix(t, "10.244.0.0/16"), mustPrefix(t, "fd00::/8")}
	tests := []struct {
		name       string
		proxies    []netip.Prefix
		remoteAddr string
		xff        []string
		want       string
	}{
		{
			name:       "no trusted proxies ignores XFF",
			proxies:    nil,
			remoteAddr: "10.244.0.5:1234",
			xff:        []string{"203.0.113.9"},
			want:       "10.244.0.5",
		},
		{
			name:       "untrusted peer cannot spoof XFF",
			proxies:    trusted,
			remoteAddr: "203.0.113.5:1234",
			xff:        []string{"198.51.100.1"},
			want:       "203.0.113.5",
		},
		{
			name:       "trusted peer without XFF uses peer IP",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			want:       "10.244.0.5",
		},
		{
			name:       "trusted peer with single XFF",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			xff:        []string{"203.0.113.9"},
			want:       "203.0.113.9",
		},
		{
			name:       "trusted peer walks right to left skipping trusted hops",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			xff:        []string{"1.2.3.4, 203.0.113.9, 10.244.0.2"},
			want:       "203.0.113.9",
		},
		{
			name:       "trusted peer handles multiple XFF headers right to left",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			xff:        []string{"1.2.3.4", "203.0.113.9, 10.244.0.2"},
			want:       "203.0.113.9",
		},
		{
			name:       "trusted peer with all trusted XFF falls back to peer",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			xff:        []string{"10.244.0.1, 10.244.0.2"},
			want:       "10.244.0.5",
		},
		{
			name:       "trusted peer with invalid right-most XFF falls back to peer",
			proxies:    trusted,
			remoteAddr: "10.244.0.5:4321",
			xff:        []string{"203.0.113.9, not-an-ip"},
			want:       "10.244.0.5",
		},
		{
			name:       "IPv4-mapped IPv6 trusted peer trusts XFF",
			proxies:    trusted,
			remoteAddr: "[::ffff:10.244.0.5]:1234",
			xff:        []string{"203.0.113.9"},
			want:       "203.0.113.9",
		},
		{
			name:       "IPv6 trusted peer trusts IPv6 XFF",
			proxies:    trusted,
			remoteAddr: "[fd00::1]:5555",
			xff:        []string{"2001:db8::1"},
			want:       "2001:db8::1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := handlers{cfg: Config{TrustedProxies: tt.proxies}}
			req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
			req.RemoteAddr = tt.remoteAddr
			for _, v := range tt.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if got := h.clientAddr(req); got != tt.want {
				t.Errorf("clientAddr() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSignInRateLimitUsesTrustedClientAddr(t *testing.T) {
	h := handlers{
		cfg:     Config{TrustedProxies: []netip.Prefix{mustPrefix(t, "10.244.0.0/16")}, Logger: slog.New(slog.DiscardHandler)},
		limiter: signin.NewLimiter(signInRate),
	}
	// Exhaust client A behind the trusted proxy.
	for i := range signInRate {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
		req.RemoteAddr = "10.244.0.5:1234"
		req.Header.Set("X-Forwarded-For", "203.0.113.1")
		if !h.allowSignIn(rec, req) {
			t.Fatalf("client A request %d unexpectedly rate-limited", i+1)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	req.RemoteAddr = "10.244.0.5:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	if h.allowSignIn(rec, req) || rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("client A past limit: allowed or status %d without Retry-After, want 429", rec.Code)
	}

	// Client B behind the same trusted proxy has its own bucket.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	req.RemoteAddr = "10.244.0.5:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.2")
	if !h.allowSignIn(rec, req) {
		t.Errorf("client B behind trusted proxy was rate-limited by client A's traffic")
	}

	// An untrusted peer spoofing X-Forwarded-For shares a single bucket.
	for i := range signInRate {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		req.Header.Set("X-Forwarded-For", "192.0.2."+string(rune('1'+i%9)))
		if !h.allowSignIn(rec, req) {
			t.Fatalf("untrusted peer request %d unexpectedly rate-limited", i+1)
		}
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/login", nil)
	req.RemoteAddr = "198.51.100.7:1234"
	req.Header.Set("X-Forwarded-For", "192.0.2.99")
	if h.allowSignIn(rec, req) || rec.Code != http.StatusTooManyRequests {
		t.Errorf("untrusted peer spoofing XFF bypassed rate limit (status %d)", rec.Code)
	}
}

func TestSecurityHeadersHSTSAndHTTPSRedirect(t *testing.T) {
	httpsPublic, _ := url.Parse("https://factory.example.com")
	httpPublic, _ := url.Parse("http://factory.example.com")
	trusted := []netip.Prefix{mustPrefix(t, "10.244.0.0/16")}

	t.Run("default sets baseline security headers without HSTS or redirect", func(t *testing.T) {
		h := New(Config{
			Ready:  func(context.Context) error { return nil },
			Logger: slog.New(slog.DiscardHandler),
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("X-Forwarded-Proto", "http")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
			t.Errorf("Referrer-Policy = %q, want same-origin", got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("Strict-Transport-Security = %q, want empty", got)
		}
	})

	t.Run("https public URL sets HSTS and redirects trusted forwarded HTTP", func(t *testing.T) {
		ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := New(Config{
			Ready:          func(context.Context) error { return nil },
			Logger:         slog.New(slog.DiscardHandler),
			UI:             ui,
			PublicURL:      httpsPublic,
			TrustedProxies: trusted,
		})

		// Trusted HTTPS sets HSTS.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/work/123", nil)
		req.RemoteAddr = "10.244.0.5:1234"
		req.Header.Set("X-Forwarded-Proto", "https")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("trusted https: status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains" {
			t.Errorf("HSTS = %q, want max-age=31536000; includeSubDomains", got)
		}

		// Direct TLS sets HSTS even from an untrusted peer.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/work/123", nil)
		req.RemoteAddr = "203.0.113.5:1234"
		req.TLS = &tls.ConnectionState{}
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains" {
			t.Errorf("direct TLS HSTS = %q, want max-age=31536000; includeSubDomains", got)
		}

		// Untrusted X-Forwarded-Proto: https does NOT set HSTS.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/work/123", nil)
		req.RemoteAddr = "203.0.113.5:1234"
		req.Header.Set("X-Forwarded-Proto", "https")
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("untrusted peer X-Forwarded-Proto=https set HSTS = %q", got)
		}

		// Trusted X-Forwarded-Proto: http redirects with 308 to PublicURL host.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/work/123?tab=logs", nil)
		req.RemoteAddr = "10.244.0.5:1234"
		req.Header.Set("X-Forwarded-Proto", "http")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusPermanentRedirect {
			t.Fatalf("trusted http redirect: status = %d, want 308", rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "https://factory.example.com/work/123?tab=logs" {
			t.Errorf("Location = %q, want https://factory.example.com/work/123?tab=logs", got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("HTTP redirect should not set HSTS, got %q", got)
		}

		// /healthz and /readyz are never redirected.
		for _, path := range []string{"/healthz", "/readyz"} {
			rec = httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, path, nil)
			req.RemoteAddr = "10.244.0.5:1234"
			req.Header.Set("X-Forwarded-Proto", "http")
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("%s with trusted X-Forwarded-Proto=http: status = %d, want 200", path, rec.Code)
			}
		}

		// Untrusted X-Forwarded-Proto: http does NOT redirect.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/work/123", nil)
		req.RemoteAddr = "203.0.113.5:1234"
		req.Header.Set("X-Forwarded-Proto", "http")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("untrusted X-Forwarded-Proto=http: status = %d, want 200", rec.Code)
		}
	})

	t.Run("http public URL neither sets HSTS nor redirects", func(t *testing.T) {
		ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := New(Config{
			Ready:          func(context.Context) error { return nil },
			Logger:         slog.New(slog.DiscardHandler),
			UI:             ui,
			PublicURL:      httpPublic,
			TrustedProxies: trusted,
		})
		for _, proto := range []string{"http", "https"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/work/123", nil)
			req.RemoteAddr = "10.244.0.5:1234"
			req.Header.Set("X-Forwarded-Proto", proto)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Header().Get("Strict-Transport-Security") != "" {
				t.Errorf("http PublicURL with proto %s: status %d HSTS %q, want 200 and no HSTS", proto, rec.Code, rec.Header().Get("Strict-Transport-Security"))
			}
		}
	})
}

func TestExcludeWorkerRoutes(t *testing.T) {
	identifyCalled := false
	h := New(Config{
		Ready:  func(context.Context) error { return errors.New("dial tcp 10.0.0.5:5432: connection refused") },
		Token:  "s3cret",
		Logger: slog.New(slog.DiscardHandler),
		IdentifyWorker: func(context.Context, string) (sandbox.Identity, error) {
			identifyCalled = true
			return sandbox.Identity{}, nil
		},
		ExcludeWorkerRoutes: true,
	})

	workerRoutes := []struct {
		method, path string
	}{
		{http.MethodPost, "/api/v1/workers"},
		{http.MethodPost, "/api/v1/workers/w1/heartbeat"},
		{http.MethodPost, "/api/v1/workers/w1/claim"},
		{http.MethodPost, "/api/v1/steps/s1/stage"},
		{http.MethodPost, "/api/v1/steps/s1/result"},
		{http.MethodPost, "/api/v1/steps/s1/release"},
		{http.MethodPut, "/api/v1/steps/s1/output"},
		{http.MethodPost, "/api/v1/work/i1/codehost-token"},
	}
	for _, rt := range workerRoutes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer s3cret")
			h.ServeHTTP(rec, req)
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.NewDecoder(rec.Body).Decode(&body)
			if rec.Code != http.StatusNotFound || body.Error.Code != "not_found" {
				t.Errorf("%s %s = %d %q, want 404 not_found", rt.method, rt.path, rec.Code, body.Error.Code)
			}
		})
	}

	// Worker pod registration and worker credentials are rejected without touching IdentifyWorker or Work.
	for _, tc := range []struct {
		name, method, path, bearer string
	}{
		{"pod SA token", http.MethodPost, "/api/v1/workers", "sa-jwt-token"},
		{"worker credential", http.MethodPost, "/api/v1/workers/w1/heartbeat", work.CredentialPrefix + "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: status = %d, want 401", tc.name, rec.Code)
			}
		})
	}
	if identifyCalled {
		t.Error("IdentifyWorker was called on a listener with ExcludeWorkerRoutes")
	}

	// Human/UI/CLI/health routes remain available.
	for _, tc := range []struct {
		method, path string
		auth         bool
		wantStatus   int
	}{
		{http.MethodGet, "/api/v1/me", true, http.StatusOK},
		{http.MethodGet, "/api/v1/admin/doctor", true, http.StatusOK},
		{http.MethodGet, "/healthz", false, http.StatusOK},
		{http.MethodPost, "/webhooks/unknown", false, http.StatusNotFound},
	} {
		t.Run("kept "+tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.auth {
				req.Header.Set("Authorization", "Bearer s3cret")
			}
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.wantStatus)
			}
		})
	}

	// /readyz hides internal error details when ExcludeWorkerRoutes is true.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var readyErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&readyErr)
	if rec.Code != http.StatusServiceUnavailable || readyErr.Error.Code != "not_ready" || readyErr.Error.Message != "not ready" {
		t.Errorf("/readyz with ExcludeWorkerRoutes = %d %+v, want 503 not_ready with generic message", rec.Code, readyErr.Error)
	}
}
