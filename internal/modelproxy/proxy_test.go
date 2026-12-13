package modelproxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/modelproxy"
	"github.com/autobutler-org/factory/internal/work"
)

type apiErr struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestProxyForwardsValidTokenAndStripsSecrets(t *testing.T) {
	t.Parallel()
	const (
		realKey    = "sk-ant-real-server-key"
		proxyToken = work.ModelProxyPrefix + "validtoken1234567890"
	)

	var gotPath, gotQuery, gotHost, gotAPIKey, gotAuth, gotCookie, gotXFF, gotXFH, gotXFP, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHost = r.Host
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotXFH = r.Header.Get("X-Forwarded-Host")
		gotXFP = r.Header.Get("X-Forwarded-Proto")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1"}`))
	}))
	t.Cleanup(upstream.Close)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   realKey,
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok != proxyToken {
				return modelproxy.Principal{}, work.ErrNotFound
			}
			return modelproxy.Principal{WorkerID: "w1", SandboxKey: "item-1/o/r", PodIP: "10.0.0.5"}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	// Send via X-Api-Key as Anthropic SDKs do, along with headers that must be stripped.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages?beta=true", strings.NewReader(`{"model":"claude"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", proxyToken)
	req.Header.Set("Authorization", "Bearer should-be-stripped")
	req.Header.Set("Cookie", "__Host-factory_session=secret")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "http")
	req.Header.Set("Anthropic-Version", "2023-06-01")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK || string(body) != `{"id":"msg_1"}` {
		t.Fatalf("response = %d %q, want 200 {\"id\":\"msg_1\"}", resp.StatusCode, body)
	}
	if gotPath != "/v1/messages" || gotQuery != "beta=true" {
		t.Errorf("upstream path/query = %q?%q, want /v1/messages?beta=true", gotPath, gotQuery)
	}
	if gotHost != u.Host {
		t.Errorf("upstream Host = %q, want %q", gotHost, u.Host)
	}
	if gotAPIKey != realKey {
		t.Errorf("upstream X-Api-Key = %q, want real key", gotAPIKey)
	}
	if gotAuth != "" || gotCookie != "" || gotXFF != "" || gotXFH != "" || gotXFP != "" {
		t.Errorf("leaked headers: auth=%q cookie=%q xff=%q xfh=%q xfp=%q", gotAuth, gotCookie, gotXFF, gotXFH, gotXFP)
	}
	if gotBody != `{"model":"claude"}` {
		t.Errorf("upstream body = %q", gotBody)
	}
}

func TestProxyAcceptsBearerFallback(t *testing.T) {
	t.Parallel()
	const (
		realKey    = "sk-ant-real-key"
		proxyToken = work.ModelProxyPrefix + "bearertoken123456"
	)

	var gotAPIKey, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	u, _ := url.Parse(upstream.URL)
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   realKey,
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok != proxyToken {
				return modelproxy.Principal{}, work.ErrNotFound
			}
			return modelproxy.Principal{WorkerID: "w1"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+proxyToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotAPIKey != realKey || gotAuth != "" {
		t.Errorf("upstream headers: X-Api-Key=%q Authorization=%q, want realKey and empty auth", gotAPIKey, gotAuth)
	}
}

func TestProxyRejectsInvalidAndWrongKindTokensWithoutCallingUpstream(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	const validToken = work.ModelProxyPrefix + "live-token"
	var revoked atomic.Bool

	u, _ := url.Parse(upstream.URL)
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   "sk-ant-real",
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok == validToken && !revoked.Load() {
				return modelproxy.Principal{WorkerID: "w1"}, nil
			}
			return modelproxy.Principal{}, work.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	tests := []struct {
		name    string
		headers map[string]string
		secret  string
	}{
		{"missing token", nil, ""},
		{"worker credential in x-api-key", map[string]string{"X-Api-Key": work.CredentialPrefix + "secret123"}, work.CredentialPrefix + "secret123"},
		{"api token in authorization", map[string]string{"Authorization": "Bearer " + work.TokenPrefix + "secret123"}, work.TokenPrefix + "secret123"},
		{"shared token", map[string]string{"Authorization": "Bearer shared-secret"}, "shared-secret"},
		{"session cookie only", map[string]string{"Cookie": "__Host-factory_session=cookieval"}, "cookieval"},
		{"unknown fmp token", map[string]string{"X-Api-Key": work.ModelProxyPrefix + "unknown999"}, work.ModelProxyPrefix + "unknown999"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			var e apiErr
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatalf("decode %q: %v", raw, err)
			}
			if resp.StatusCode != http.StatusUnauthorized || e.Error.Code != "unauthorized" {
				t.Errorf("got %d %q, want 401 unauthorized", resp.StatusCode, e.Error.Code)
			}
			if tc.secret != "" && strings.Contains(string(raw), tc.secret) {
				t.Errorf("error body echoed secret %q: %s", tc.secret, raw)
			}
		})
	}
	if n := upstreamCalls.Load(); n != 0 {
		t.Errorf("upstream was called %d times for unauthorized requests, want 0", n)
	}

	// Valid token works, then fails immediately once revoked.
	doValid := func() int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", validToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if got := doValid(); got != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200", got)
	}
	revoked.Store(true)
	if got := doValid(); got != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", got)
	}
	if n := upstreamCalls.Load(); n != 1 {
		t.Errorf("upstream calls = %d, want 1", n)
	}
}

func TestProxyStreamsSSEIncrementally(t *testing.T) {
	t.Parallel()
	const proxyToken = work.ModelProxyPrefix + "streamtoken"
	releaseSecond := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		fmt.Fprint(w, "data: chunk-1\n\n")
		_ = rc.Flush()
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: chunk-2\n\n")
		_ = rc.Flush()
	}))
	t.Cleanup(upstream.Close)

	u, _ := url.Parse(upstream.URL)
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   "sk-ant-real",
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok != proxyToken {
				return modelproxy.Principal{}, errors.New("bad")
			}
			return modelproxy.Principal{WorkerID: "w1"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Run behind a real http.Server with a very short WriteTimeout to prove the
	// proxy clears the per-request write deadline for streaming responses.
	srv := httptest.NewUnstartedServer(h)
	srv.Config.WriteTimeout = 150 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", proxyToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "data: chunk-1" {
		t.Fatalf("first SSE line = %q, %v; want data: chunk-1 before chunk-2 is sent", line1, err)
	}
	// Sleep longer than WriteTimeout before letting upstream send chunk-2.
	time.Sleep(250 * time.Millisecond)
	close(releaseSecond)

	// Consume blank line then second chunk.
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("blank line: %v", err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line2) != "data: chunk-2" {
		t.Fatalf("second SSE line = %q, %v; want data: chunk-2", line2, err)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()
	auth := func(context.Context, string) (modelproxy.Principal, error) { return modelproxy.Principal{}, nil }
	if _, err := modelproxy.New(modelproxy.Config{Authenticate: auth}); err == nil {
		t.Error("New without APIKey succeeded, want error")
	}
	if _, err := modelproxy.New(modelproxy.Config{APIKey: "sk-ant"}); err == nil {
		t.Error("New without Authenticate succeeded, want error")
	}
	badURL, _ := url.Parse("not-a-url")
	if _, err := modelproxy.New(modelproxy.Config{APIKey: "sk-ant", Authenticate: auth, Upstream: badURL}); err == nil {
		t.Error("New with schemeless upstream succeeded, want error")
	}
	if _, err := modelproxy.New(modelproxy.Config{APIKey: "sk-ant", Authenticate: auth}); err != nil {
		t.Errorf("New with default upstream failed: %v", err)
	}
}
