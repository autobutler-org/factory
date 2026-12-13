package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/modelproxy"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

func TestModelProxyRouteIsolationAndBodyCap(t *testing.T) {
	t.Parallel()
	const (
		proxyTok = work.ModelProxyPrefix + "sandboxtoken123456"
		realKey  = "sk-ant-real-key"
	)

	var gotBytes int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != realKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotBytes = len(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   realKey,
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok != proxyTok {
				return modelproxy.Principal{}, work.ErrNotFound
			}
			return modelproxy.Principal{WorkerID: "w1", SandboxKey: "item/o/r"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"with auth on", token},
		{"with auth off", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(api.New(api.Config{
				Ready:      func(context.Context) error { return nil },
				Token:      tc.token,
				Logger:     slog.New(slog.DiscardHandler),
				ModelProxy: proxy,
			}))
			t.Cleanup(srv.Close)

			// An fmp_... token is refused on every /api/v1 route.
			for _, route := range []struct{ method, path string }{
				{http.MethodGet, "/api/v1/me"},
				{http.MethodGet, "/api/v1/work"},
				{http.MethodPost, "/api/v1/workers"},
				{http.MethodPost, "/api/v1/workers/w1/heartbeat"},
			} {
				req, err := http.NewRequestWithContext(t.Context(), route.method, srv.URL+route.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+proxyTok)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				var e apiError
				_ = json.Unmarshal(raw, &e)
				if resp.StatusCode != http.StatusUnauthorized || e.Error.Code != "unauthorized" {
					t.Errorf("%s %s with fmp_ token = %d %q, want 401 unauthorized", route.method, route.path, resp.StatusCode, e.Error.Code)
				}
				if strings.Contains(string(raw), proxyTok) {
					t.Errorf("%s %s echoed proxy token in error body", route.method, route.path)
				}
			}

			// A worker credential, API token, or shared token is refused on /proxy/anthropic/*.
			for _, bad := range []string{work.CredentialPrefix + "abc", work.TokenPrefix + "abc", token} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Api-Key", bad)
				req.Header.Set("Authorization", "Bearer "+bad)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("proxy with %q = %d, want 401", bad, resp.StatusCode)
				}
			}

			// A valid fmp_ token can send a request larger than api.MaxBodyBytes (1 MiB)
			// up to modelproxy.MaxBodyBytes (32 MiB).
			bigBody := bytes.Repeat([]byte("a"), api.MaxBodyBytes+1024)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", bytes.NewReader(bigBody))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Api-Key", proxyTok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || gotBytes != len(bigBody) {
				t.Errorf("proxy 1MiB+ request = %d (got %d bytes), want 200 (%d bytes)", resp.StatusCode, gotBytes, len(bigBody))
			}
		})
	}
}

func TestModelProxyDisabledReturns404(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(api.New(api.Config{
		Ready:  func(context.Context) error { return nil },
		Token:  token,
		Logger: slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", work.ModelProxyPrefix+"anything")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when ModelProxy is nil", resp.StatusCode)
	}
}

func TestModelProxyExcludedWhenExcludeWorkerRoutes(t *testing.T) {
	t.Parallel()
	const (
		proxyTok = work.ModelProxyPrefix + "sandboxtoken123456"
		realKey  = "sk-ant-real-key"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("upstream should not be called when ExcludeWorkerRoutes is true")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(modelproxy.Config{
		Upstream: u,
		APIKey:   realKey,
		Authenticate: func(_ context.Context, tok string) (modelproxy.Principal, error) {
			if tok != proxyTok {
				return modelproxy.Principal{}, work.ErrNotFound
			}
			return modelproxy.Principal{WorkerID: "w1", SandboxKey: "item/o/r"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.New(api.Config{
		Ready:               func(context.Context) error { return nil },
		Token:               token,
		Logger:              slog.New(slog.DiscardHandler),
		ModelProxy:          proxy,
		ExcludeWorkerRoutes: true,
	}))
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", proxyTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when ExcludeWorkerRoutes is true", resp.StatusCode)
	}
}

func TestRegisterPodReturnsModelProxyTokenOnlyWhenConfigured(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-ant-real" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_ok"}`))
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)

	type podReply struct {
		ID              string `json:"id"`
		Credential      string `json:"credential"`
		ModelProxyToken string `json:"model_proxy_token"`
		ModelProxyPath  string `json:"model_proxy_path"`
	}

	t.Run("disabled", func(t *testing.T) {
		identities := map[string]sandbox.Identity{
			"sa-1": {Sandbox: "worker-a", Key: "item-1/o/a", Pod: "worker-a-1", PodUID: "uid-1", PodIP: "10.0.0.1"},
		}
		c, _ := identityServer(t, identities)
		var got podReply
		if resp := c.as("sa-1", http.MethodPost, "/api/v1/workers", `{"capabilities":{"harnesses":["claude-code"]}}`, &got); resp.StatusCode != http.StatusOK {
			t.Fatalf("register = %d", resp.StatusCode)
		}
		if got.ModelProxyToken != "" || got.ModelProxyPath != "" {
			t.Errorf("got proxy fields %+v when proxy is disabled, want empty", got)
		}
	})

	t.Run("enabled", func(t *testing.T) {
		svc := work.New(dbtest.NewDB(t))
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		proxy, err := modelproxy.New(modelproxy.Config{
			Upstream: u,
			APIKey:   "sk-ant-real",
			Logger:   logger,
			Authenticate: func(ctx context.Context, tok string) (modelproxy.Principal, error) {
				p, err := svc.WorkerByModelProxyToken(ctx, tok)
				if err != nil {
					return modelproxy.Principal{}, err
				}
				return modelproxy.Principal{WorkerID: p.WorkerID, SandboxKey: p.SandboxKey, PodIP: p.PodIP}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		identities := map[string]sandbox.Identity{}
		srv := httptest.NewServer(api.New(api.Config{
			Work:       svc,
			Ready:      func(context.Context) error { return nil },
			Token:      token,
			Logger:     logger,
			ModelProxy: proxy,
			IdentifyWorker: func(_ context.Context, bearer string) (sandbox.Identity, error) {
				id, ok := identities[bearer]
				if !ok {
					return sandbox.Identity{}, sandbox.ErrUnauthenticated
				}
				return id, nil
			},
		}))
		t.Cleanup(srv.Close)
		c := &client{t: t, srv: srv}

		it := c.enqueue(`{"title":"x","repos":["o/a"]}`).Item
		plan(t, svc)
		identities["sa-a"] = sandbox.Identity{Sandbox: "worker-a", Key: it.ID + "/o/a", Pod: "worker-a-1", PodUID: "uid-a", PodIP: "10.0.0.9"}

		var got podReply
		if resp := c.as("sa-a", http.MethodPost, "/api/v1/workers", `{"capabilities":{"harnesses":["claude-code"]}}`, &got); resp.StatusCode != http.StatusOK {
			t.Fatalf("register = %d", resp.StatusCode)
		}
		if !strings.HasPrefix(got.ModelProxyToken, work.ModelProxyPrefix) || got.ModelProxyPath != modelproxy.DefaultPath {
			t.Fatalf("registered %+v, want fmp_ token and %s path", got, modelproxy.DefaultPath)
		}
		if strings.Contains(logs.String(), got.ModelProxyToken) {
			t.Errorf("server log leaked model proxy token: %s", logs.String())
		}

		// Proxy token is refused before an implement/review/fix step is running.
		callProxy := func() int {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+got.ModelProxyPath+"/v1/messages", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Api-Key", got.ModelProxyToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		if status := callProxy(); status != http.StatusUnauthorized {
			t.Fatalf("before implement: proxy status = %d, want 401", status)
		}

		// Claim workspace -> still 401 -> complete workspace -> claim implement -> 200!
		var ws claimJSON
		if resp := c.as(got.Credential, http.MethodPost, "/api/v1/workers/"+got.ID+"/claim", "", &ws); resp.StatusCode != http.StatusOK {
			t.Fatalf("claim workspace: %d", resp.StatusCode)
		}
		if status := callProxy(); status != http.StatusUnauthorized {
			t.Fatalf("during workspace: proxy status = %d, want 401", status)
		}
		if resp := c.as(got.Credential, http.MethodPost, "/api/v1/steps/"+ws.Step.ID+"/result", `{"worker_id":"`+got.ID+`","outcome":"succeeded","result":{"branch":"b"}}`, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("complete workspace: %d", resp.StatusCode)
		}

		var impl claimJSON
		if resp := c.as(got.Credential, http.MethodPost, "/api/v1/workers/"+got.ID+"/claim", "", &impl); resp.StatusCode != http.StatusOK {
			t.Fatalf("claim implement: %d", resp.StatusCode)
		}
		if status := callProxy(); status != http.StatusOK {
			t.Fatalf("during implement: proxy status = %d, want 200", status)
		}
		// Finish implement -> immediately 401 again!
		if resp := c.as(got.Credential, http.MethodPost, "/api/v1/steps/"+impl.Step.ID+"/result", `{"worker_id":"`+got.ID+`","outcome":"succeeded","result":{}}`, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("complete implement: %d", resp.StatusCode)
		}
		if status := callProxy(); status != http.StatusUnauthorized {
			t.Fatalf("after implement: proxy status = %d, want 401", status)
		}
	})
}
