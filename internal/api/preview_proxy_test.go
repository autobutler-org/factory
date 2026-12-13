package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	stepplan "github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/previewproxy"
	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/autobutler-org/factory/internal/telemetry"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/gorilla/websocket"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func serverHostPort(t *testing.T, srv *httptest.Server) (string, int) {
	t.Helper()
	u := mustParseURL(t, srv.URL)
	h, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return h, port
}

func TestPreviewProxyFullStackWebSocketSSEAndIsolation(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	releaseSSE := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				mt, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if err := conn.WriteMessage(mt, append([]byte("ws:"), msg...)); err != nil {
					return
				}
			}
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "no flusher", http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, "data: one\n\n")
			flusher.Flush()
			select {
			case <-releaseSSE:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: two\n\n")
			flusher.Flush()
		case "/upload":
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strconv.FormatInt(n, 10)))
		default:
			w.Header().Add("Set-Cookie", "app_ok=1; Path=/")
			w.Header().Add("Set-Cookie", "evil=1; Domain=factory.example.com; Path=/")
			w.Header().Add("Set-Cookie", "__Host-factory_session=steal; Path=/; Secure")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("user=" + r.Header.Get(previewproxy.UserHeader) + ";cookie=" + r.Header.Get("Cookie")))
		}
	}))
	defer upstream.Close()
	ip, port := serverHostPort(t, upstream)

	tel, err := telemetry.New("test", telemetry.NoTracing())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	pp, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustParseURL(t, "http://factory.example.com"),
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			if pod != "pod-1" {
				return previewproxy.Target{}, work.ErrNotFound
			}
			return previewproxy.Target{ID: "p1", WorkItemID: "w1", PodName: pod, PodIP: ip, Port: port, State: work.PreviewReady}, nil
		},
		AuthenticateCookie: func(_ context.Context, pod, val string) (previewproxy.Session, error) {
			if pod == "pod-1" && val == "valid-cookie" {
				return previewproxy.Session{PodName: pod, WorkItemID: "w1", Subject: "sub-alice", Name: "alice@example.com"}, nil
			}
			return previewproxy.Session{}, work.ErrNotFound
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, work.ErrNotFound
		},
		OnProxyRequest: func(sc string) {
			tel.RecordPreviewProxyRequest(context.Background(), sc)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	uiCalled := false
	handler := tel.Instrument(api.New(api.Config{
		Ready:                  func(context.Context) error { return nil },
		Token:                  "shared-secret",
		Logger:                 slog.New(slog.DiscardHandler),
		PreviewDomain:          "previews.example.dev",
		PreviewProxy:           pp,
		PreviewMaxRequestBytes: 2 << 20,
		UI: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			uiCalled = true
			w.WriteHeader(http.StatusOK)
		}),
	}))
	srv := httptest.NewServer(handler)
	defer srv.Close()

	t.Run("preview host never reaches /api/v1 or factory UI", func(t *testing.T) {
		for _, path := range []string{"/api/v1/work", "/healthz", "/"} {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "unknown-pod.previews.example.dev"
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("unknown pod on %s: status = %d, want 404", path, resp.StatusCode)
			}
		}
		if uiCalled {
			t.Error("factory UI was called for a preview host request")
		}
	})

	t.Run("cookie isolation through api.New and otelhttp", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "pod-1.previews.example.dev"
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid-cookie"})
		req.AddCookie(&http.Cookie{Name: "__Host-factory_session", Value: "factory-secret"})
		req.AddCookie(&http.Cookie{Name: "app_pref", Value: "compact"})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
		}
		if string(body) != "user=alice@example.com;cookie=app_pref=compact" {
			t.Errorf("body = %q", body)
		}
		for _, c := range resp.Cookies() {
			if c.Name == "evil" || c.Name == "__Host-factory_session" {
				t.Errorf("leaked forbidden upstream Set-Cookie %+v", c)
			}
		}
	})

	t.Run("preview host allows bodies up to PreviewMaxRequestBytes", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), int(api.MaxBodyBytes)+1024)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/upload", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "pod-1.previews.example.dev"
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid-cookie"})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != strconv.Itoa(len(payload)) {
			t.Fatalf("upload status = %d body = %q, want 200 and %d", resp.StatusCode, body, len(payload))
		}
	})

	t.Run("WebSocket upgrade through telemetry.Instrument and api.New", func(t *testing.T) {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
		hdr := http.Header{
			"Host":   {"pod-1.previews.example.dev"},
			"Cookie": {previewproxy.CookieName + "=valid-cookie"},
		}
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			var code int
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("ws dial (status %d): %v", code, err)
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
			t.Fatal(err)
		}
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if string(msg) != "ws:ping" {
			t.Errorf("ws reply = %q, want ws:ping", msg)
		}
	})

	t.Run("SSE streams unbuffered through telemetry.Instrument and api.New", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/sse", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "pod-1.previews.example.dev"
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid-cookie"})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		lines := make(chan string, 2)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if l := sc.Text(); strings.HasPrefix(l, "data: ") {
					lines <- l
				}
			}
		}()
		select {
		case got := <-lines:
			if got != "data: one" {
				t.Fatalf("first SSE = %q, want data: one", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first SSE chunk")
		}
		close(releaseSSE)
		select {
		case got := <-lines:
			if got != "data: two" {
				t.Fatalf("second SSE = %q, want data: two", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for second SSE chunk")
		}
		wg.Wait()
	})
}

func TestPreviewHostHTTPToHTTPSRedirectUsesPreviewHost(t *testing.T) {
	pp, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustParseURL(t, "https://factory.example.com"),
		LookupPod: func(context.Context, string) (previewproxy.Target, error) {
			return previewproxy.Target{}, work.ErrNotFound
		},
		AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
			return previewproxy.Session{}, work.ErrNotFound
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, work.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	trusted := []netip.Prefix{netip.MustParsePrefix("10.244.0.0/16")}
	h := api.New(api.Config{
		Ready:          func(context.Context) error { return nil },
		Logger:         slog.New(slog.DiscardHandler),
		TrustedProxies: trusted,
		PublicURL:      mustParseURL(t, "https://factory.example.com"),
		PreviewProxy:   pp,
	})

	req := httptest.NewRequest(http.MethodGet, "http://pod-abc.previews.example.dev/app?q=1", nil)
	req.Host = "pod-abc.previews.example.dev"
	req.RemoteAddr = "10.244.0.5:4321"
	req.Header.Set("X-Forwarded-Proto", "http")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("status = %d, want 308", rec.Code)
	}
	want := "https://pod-abc.previews.example.dev/app?q=1"
	if got := rec.Header().Get("Location"); got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestAuthPreviewAuthorizationAndEndToEndFlow(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	svc := work.New(pool).WithConfigs(work.Configs{
		Host: func(_ context.Context, _ string) (codehost.Host, error) {
			return &codehost.Fake{Files: map[string]string{
				repoconfig.Path: "gate = \"make check\"\n[preview]\ncommand = \"make preview\"\nport = 3000\n",
			}}, nil
		},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello:" + r.Header.Get(previewproxy.UserHeader)))
	}))
	defer upstream.Close()
	ip, port := serverHostPort(t, upstream)

	// Create work item and advance to preview.
	created, err := svc.Upsert(ctx, work.NewItem{
		Title:      "preview auth flow",
		Source:     "github",
		ExternalID: "99",
		Repos:      []string{"o/web"},
	}, work.Actor{Kind: work.ActorUser, ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	itemID := created.Item.ID
	w, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "w1", Kind: work.WorkerCluster, Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartReady(ctx, []string{"claude-code"}, 10); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		cl, ok, cErr := svc.ClaimStep(ctx, w.ID, itemID+"/o/web")
		if cErr != nil {
			t.Fatal(cErr)
		}
		if !ok {
			break
		}
		res := work.StepResult{Outcome: work.StepSucceeded}
		if cl.Step.Kind == stepplan.Gate {
			res.Result = json.RawMessage(`{"verdict":"pass"}`)
		}
		if _, err := svc.ReportStepResult(ctx, cl.Step.ID, w.ID, res); err != nil {
			t.Fatal(err)
		}
		if cl.Step.Kind == stepplan.OpenPR {
			break
		}
	}
	reg, err := svc.RegisterPod(ctx, work.WorkerInput{
		Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}},
	}, work.Pod{
		Sandbox: "worker-p1",
		Key:     itemID + "/o/web/preview",
		Name:    "worker-p1-pod",
		UID:     "uid-p1",
		IP:      ip,
	})
	if err != nil {
		t.Fatal(err)
	}
	prevClaim, ok, err := svc.ClaimStep(ctx, reg.Worker.ID, itemID+"/o/web/preview")
	if err != nil || !ok {
		t.Fatalf("claim preview step: %v %v", ok, err)
	}
	if _, err := svc.ReportPreview(ctx, prevClaim.Step.ID, reg.Worker.ID, work.PreviewReportInput{
		Port:  port,
		State: work.PreviewReady,
	}, "previews.example.dev"); err != nil {
		t.Fatal(err)
	}

	// Build API with preview proxy wired to svc.
	pubURL := mustParseURL(t, "http://factory.example.com")
	pp, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: pubURL,
		LookupPod: func(ctx context.Context, pod string) (previewproxy.Target, error) {
			tg, err := svc.PreviewTargetByPod(ctx, pod)
			if err != nil {
				return previewproxy.Target{}, err
			}
			return previewproxy.Target{
				ID: tg.ID, WorkItemID: tg.WorkItemID, Repo: tg.Repo, PodName: tg.PodName,
				PodIP: tg.PodIP, Port: int(tg.Port), URL: tg.URL, State: tg.State, StopReason: tg.StopReason,
			}, nil
		},
		AuthenticateCookie: func(ctx context.Context, pod, val string) (previewproxy.Session, error) {
			s, err := svc.PreviewSession(ctx, val, pod)
			if err != nil {
				return previewproxy.Session{}, err
			}
			return previewproxy.Session{PodName: s.PodName, WorkItemID: s.WorkItemID, Subject: s.Subject, Name: s.Name}, nil
		},
		ExchangeCode: func(ctx context.Context, pod, code string) (previewproxy.CodeExchange, error) {
			taken, err := svc.TakePreviewAuthCode(ctx, code)
			if err != nil {
				return previewproxy.CodeExchange{}, err
			}
			if taken.PodName != pod {
				return previewproxy.CodeExchange{}, previewproxy.ErrUnauthorized
			}
			cv, err := svc.CreatePreviewSession(ctx, work.NewPreviewSession{
				PodName: taken.PodName, WorkItemID: taken.WorkItemID, Subject: taken.Subject, Name: taken.Name, Scopes: taken.Scopes,
			}, work.PreviewSessionTTL)
			if err != nil {
				return previewproxy.CodeExchange{}, err
			}
			return previewproxy.CodeExchange{CookieValue: cv, ReturnTo: taken.ReturnTo, Subject: taken.Subject, Name: taken.Name}, nil
		},
		RecordFirstOpen: func(ctx context.Context, previewID, actorName string) error {
			_, err := svc.RecordPreviewFirstOpen(ctx, previewID, work.Actor{Kind: work.ActorUser, ID: actorName})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := api.New(api.Config{
		Work:          svc,
		Ready:         func(context.Context) error { return nil },
		Token:         "shared-secret",
		Logger:        slog.New(slog.DiscardHandler),
		PublicURL:     pubURL,
		PreviewDomain: "previews.example.dev",
		PreviewProxy:  pp,
	})

	// Token without ScopeRead -> 403.
	_, enqueueOnly, err := svc.CreateToken(ctx, work.TokenInput{Name: "enq", Scopes: []auth.Scope{auth.ScopeEnqueue}, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// Token restricted to a different repo -> 403.
	_, wrongRepo, err := svc.CreateToken(ctx, work.TokenInput{Name: "other-repo", Scopes: auth.Viewer.Scopes(), Repos: []string{"o/other"}, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// Token restricted to a different source -> 403.
	_, wrongSource, err := svc.CreateToken(ctx, work.TokenInput{Name: "other-src", Scopes: auth.Viewer.Scopes(), Sources: []string{"jira"}, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// Authorized viewer token -> 302 to callback.
	_, allowedViewer, err := svc.CreateToken(ctx, work.TokenInput{Name: "viewer", Scopes: auth.Viewer.Scopes(), Repos: []string{"o/web"}, Sources: []string{"github"}, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"missing ScopeRead", enqueueOnly},
		{"disallowed repo", wrongRepo},
		{"disallowed source", wrongSource},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://factory.example.com/auth/preview?pod=worker-p1-pod&return_to=/app", nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403 (body %s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Authorized token mints code -> callback sets cookie -> proxied request succeeds.
	authReq := httptest.NewRequest(http.MethodGet, "http://factory.example.com/auth/preview?pod=worker-p1-pod&return_to=/app", nil)
	authReq.Header.Set("Authorization", "Bearer "+allowedViewer)
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("auth/preview status = %d, want 302 (body %s)", authRec.Code, authRec.Body.String())
	}
	cbURL := mustParseURL(t, authRec.Header().Get("Location"))
	if cbURL.Host != "worker-p1-pod.previews.example.dev" || cbURL.Path != previewproxy.CallbackPath {
		t.Fatalf("unexpected callback URL: %s", cbURL)
	}

	cbReq := httptest.NewRequest(http.MethodGet, cbURL.String(), nil)
	cbReq.Host = cbURL.Host
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || cbRec.Header().Get("Location") != "/app" {
		t.Fatalf("callback status = %d location = %q", cbRec.Code, cbRec.Header().Get("Location"))
	}
	var previewCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == previewproxy.CookieName {
			previewCookie = c
		}
	}
	if previewCookie == nil {
		t.Fatal("callback did not set preview cookie")
	}

	appReq := httptest.NewRequest(http.MethodGet, "http://worker-p1-pod.previews.example.dev/app", nil)
	appReq.Host = "worker-p1-pod.previews.example.dev"
	appReq.AddCookie(previewCookie)
	appRec := httptest.NewRecorder()
	h.ServeHTTP(appRec, appReq)
	if appRec.Code != http.StatusOK || appRec.Body.String() != "hello:token:viewer" {
		t.Fatalf("proxied request = %d %q, want 200 hello:token:viewer", appRec.Code, appRec.Body.String())
	}
}
