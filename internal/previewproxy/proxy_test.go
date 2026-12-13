package previewproxy_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/previewproxy"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/gorilla/websocket"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func hostPort(t *testing.T, srv *httptest.Server) (string, int) {
	t.Helper()
	u := mustURL(t, srv.URL)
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

func TestNormalizeDomainAndHostPod(t *testing.T) {
	p, err := previewproxy.New(previewproxy.Config{
		Domain:    ".Previews.Example.Dev.",
		PublicURL: mustURL(t, "https://factory.example.com"),
		LookupPod: func(context.Context, string) (previewproxy.Target, error) {
			return previewproxy.Target{}, previewproxy.ErrNotFound
		},
		AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
			return previewproxy.Session{}, previewproxy.ErrUnauthorized
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, previewproxy.ErrNotFound
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.Domain() != "previews.example.dev" {
		t.Fatalf("Domain = %q, want previews.example.dev", p.Domain())
	}

	tests := []struct {
		host    string
		wantPod string
		wantOK  bool
	}{
		{"worker-abc.previews.example.dev", "worker-abc", true},
		{"WORKER-ABC.PREVIEWS.EXAMPLE.DEV:443", "worker-abc", true},
		{"a.previews.example.dev", "a", true},
		{"previews.example.dev", "", false},
		{"nested.worker-abc.previews.example.dev", "", false},
		{"-bad.previews.example.dev", "", false},
		{"bad-.previews.example.dev", "", false},
		{"bad_name.previews.example.dev", "", false},
		{"worker-abc.other.example.dev", "", false},
		{"factory.example.com", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		pod, ok := p.HostPod(tt.host)
		if ok != tt.wantOK || pod != tt.wantPod {
			t.Errorf("HostPod(%q) = (%q, %v), want (%q, %v)", tt.host, pod, ok, tt.wantPod, tt.wantOK)
		}
	}

	for _, bad := range []string{"", "https://previews.example.dev", "previews.example.dev:443", "previews.example.dev/path", "bad_label.example.dev"} {
		if _, err := previewproxy.NormalizeDomain(bad); err == nil {
			t.Errorf("NormalizeDomain(%q) succeeded, want error", bad)
		}
	}
}

func TestUnknownAndInvalidPodsReturn404NeverHitUpstream(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustURL(t, "https://factory.example.com"),
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			return previewproxy.Target{}, work.ErrNotFound
		},
		AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
			return previewproxy.Session{Name: "alice"}, nil
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, previewproxy.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, host := range []string{
		"unknown-pod.previews.example.dev",
		"nested.pod.previews.example.dev",
		"factory.example.com",
		"previews.example.dev",
	} {
		req := httptest.NewRequest(http.MethodGet, "https://"+host+"/secret", nil)
		req.Host = host
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid"})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("host %q: status = %d, want 404", host, rec.Code)
		}
	}
	if upstreamHits.Load() != 0 {
		t.Errorf("upstream was hit %d times, want 0", upstreamHits.Load())
	}
}

func TestUnauthenticatedRedirectsWithoutLeakingStateOrHittingUpstream(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	ip, port := hostPort(t, upstream)

	for _, state := range []string{work.PreviewStarting, work.PreviewReady, work.PreviewStopped, work.PreviewFailed} {
		t.Run(state, func(t *testing.T) {
			p, err := previewproxy.New(previewproxy.Config{
				Domain:    "previews.example.dev",
				PublicURL: mustURL(t, "https://factory.example.com"),
				LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
					return previewproxy.Target{ID: "p1", WorkItemID: "w1", PodName: pod, PodIP: ip, Port: port, State: state}, nil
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
			req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev/app?x=1", nil)
			req.Host = "pod-1.previews.example.dev"
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			wantLoc := "https://factory.example.com/auth/preview?pod=pod-1&return_to=%2Fapp%3Fx%3D1"
			if got := rec.Header().Get("Location"); got != wantLoc {
				t.Errorf("Location = %q, want %q", got, wantLoc)
			}
		})
	}
	if upstreamHits.Load() != 0 {
		t.Errorf("upstream was hit %d times, want 0", upstreamHits.Load())
	}
}

func TestCallbackSetsHostOnlyCookieAndRecordsFirstOpen(t *testing.T) {
	var openedID, openedBy string
	var exchangedPod, exchangedCode string

	p, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustURL(t, "https://factory.example.com"),
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			return previewproxy.Target{ID: "prev-1", WorkItemID: "item-1", PodName: pod, State: work.PreviewReady}, nil
		},
		AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
			return previewproxy.Session{}, previewproxy.ErrUnauthorized
		},
		ExchangeCode: func(_ context.Context, pod, code string) (previewproxy.CodeExchange, error) {
			exchangedPod, exchangedCode = pod, code
			if code != "good-code" {
				return previewproxy.CodeExchange{}, work.ErrNotFound
			}
			return previewproxy.CodeExchange{
				CookieValue: "sess-secret-1",
				ReturnTo:    "/dashboard?tab=2",
				Subject:     "sub-alice",
				Name:        "alice@example.com",
			}, nil
		},
		RecordFirstOpen: func(_ context.Context, previewID, actorName string) error {
			openedID, openedBy = previewID, actorName
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev"+previewproxy.CallbackPath+"?code=good-code", nil)
	req.Host = "pod-1.previews.example.dev"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 (body %q)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/dashboard?tab=2" {
		t.Errorf("Location = %q, want /dashboard?tab=2", got)
	}
	if exchangedPod != "pod-1" || exchangedCode != "good-code" {
		t.Errorf("exchanged (%q, %q), want (pod-1, good-code)", exchangedPod, exchangedCode)
	}
	if openedID != "prev-1" || openedBy != "alice@example.com" {
		t.Errorf("RecordFirstOpen = (%q, %q), want (prev-1, alice@example.com)", openedID, openedBy)
	}

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != previewproxy.CookieName || c.Value != "sess-secret-1" {
		t.Errorf("cookie = %+v", c)
	}
	if !c.HttpOnly || !c.Secure || c.Path != "/" || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 3600 {
		t.Errorf("cookie attributes = %+v", c)
	}
	if c.Domain != "" {
		t.Errorf("cookie Domain = %q, want empty (host-only)", c.Domain)
	}

	// Bad/reused code returns 401.
	badReq := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev"+previewproxy.CallbackPath+"?code=reused", nil)
	badReq.Host = "pod-1.previews.example.dev"
	badRec := httptest.NewRecorder()
	p.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Errorf("bad code status = %d, want 401", badRec.Code)
	}
}

func TestHeaderAndCookieScrubbing(t *testing.T) {
	var gotHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		// Hostile and benign Set-Cookie headers from preview app.
		w.Header().Add("Set-Cookie", "app_sid=ok123; Path=/; HttpOnly")
		w.Header().Add("Set-Cookie", "evil_parent=1; Domain=factory.example.com; Path=/")
		w.Header().Add("Set-Cookie", "evil_wild=1; Domain=.previews.example.dev; Path=/")
		w.Header().Add("Set-Cookie", "scoped_self=ok456; Domain=pod-1.previews.example.dev; Path=/")
		w.Header().Add("Set-Cookie", "__Host-factory_session=forged; Path=/; Secure")
		w.Header().Add("Set-Cookie", "__Host-factory_preview=forged; Path=/; Secure")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied"))
	}))
	defer upstream.Close()
	ip, port := hostPort(t, upstream)

	var recorded []string
	p, err := previewproxy.New(previewproxy.Config{
		Domain:      "previews.example.dev",
		PublicURL:   mustURL(t, "https://factory.example.com"),
		SharedToken: "shared-secret-value",
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			return previewproxy.Target{ID: "p1", WorkItemID: "w1", PodName: pod, PodIP: ip, Port: port, State: work.PreviewReady}, nil
		},
		AuthenticateCookie: func(_ context.Context, pod, val string) (previewproxy.Session, error) {
			if pod == "pod-1" && val == "valid-preview-sess" {
				return previewproxy.Session{PodName: pod, WorkItemID: "w1", Subject: "sub-1", Name: "alice@example.com"}, nil
			}
			return previewproxy.Session{}, work.ErrNotFound
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, work.ErrNotFound
		},
		OnProxyRequest: func(sc string) { recorded = append(recorded, sc) },
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("strips factory cookies, CSRF, spoofed X-Factory headers, and factory bearer tokens", func(t *testing.T) {
		for _, authHeader := range []string{
			"Bearer fat_123456",
			"Bearer fwc_abcdef",
			"Bearer fmp_secret",
			"Bearer shared-secret-value",
		} {
			req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev/hello", nil)
			req.Host = "pod-1.previews.example.dev"
			req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid-preview-sess"})
			req.AddCookie(&http.Cookie{Name: "__Host-factory_session", Value: "factory-sess"})
			req.AddCookie(&http.Cookie{Name: "__Host-factory_sign_in", Value: "factory-signin"})
			req.AddCookie(&http.Cookie{Name: "app_theme", Value: "dark"})
			req.Header.Set("X-Csrf-Token", "csrf-secret")
			req.Header.Set("X-Factory-User", "spoofed-admin")
			req.Header.Set("X-Factory-Role", "admin")
			req.Header.Set("Authorization", authHeader)

			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := gotHeaders.Get("Cookie"); got != "app_theme=dark" {
				t.Errorf("forwarded Cookie = %q, want app_theme=dark", got)
			}
			if got := gotHeaders.Get("X-Csrf-Token"); got != "" {
				t.Errorf("forwarded X-CSRF-Token = %q, want empty", got)
			}
			if got := gotHeaders.Get("X-Factory-Role"); got != "" {
				t.Errorf("forwarded X-Factory-Role = %q, want empty", got)
			}
			if got := gotHeaders.Get(previewproxy.UserHeader); got != "alice@example.com" {
				t.Errorf("forwarded %s = %q, want alice@example.com", previewproxy.UserHeader, got)
			}
			if got := gotHeaders.Get("Authorization"); got != "" {
				t.Errorf("forwarded Authorization for %q = %q, want empty", authHeader, got)
			}

			// Verify upstream Set-Cookie filtering.
			gotCookies := rec.Result().Cookies()
			byName := map[string]*http.Cookie{}
			for _, c := range gotCookies {
				byName[c.Name] = c
			}
			if _, ok := byName["evil_parent"]; ok {
				t.Error("evil_parent cookie with Domain=factory.example.com was not dropped")
			}
			if _, ok := byName["evil_wild"]; ok {
				t.Error("evil_wild cookie with Domain=.previews.example.dev was not dropped")
			}
			if _, ok := byName["__Host-factory_session"]; ok {
				t.Error("__Host-factory_session Set-Cookie was not dropped")
			}
			if _, ok := byName["__Host-factory_preview"]; ok {
				t.Error("__Host-factory_preview Set-Cookie was not dropped")
			}
			if c, ok := byName["app_sid"]; !ok || c.Value != "ok123" || c.Domain != "" {
				t.Errorf("app_sid cookie = %+v, want ok123 host-only", c)
			}
			if c, ok := byName["scoped_self"]; !ok || c.Value != "ok456" || c.Domain != "" {
				t.Errorf("scoped_self cookie = %+v, want ok456 with Domain stripped", c)
			}
		}
	})

	t.Run("preserves non-factory app Authorization header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev/api", nil)
		req.Host = "pod-1.previews.example.dev"
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "valid-preview-sess"})
		req.Header.Set("Authorization", "Bearer app_own_jwt_token")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := gotHeaders.Get("Authorization"); got != "Bearer app_own_jwt_token" {
			t.Errorf("forwarded Authorization = %q, want app token preserved", got)
		}
	})

	if len(recorded) == 0 || recorded[0] != "2xx" {
		t.Errorf("OnProxyRequest recorded %v, want 2xx entries", recorded)
	}
}

func TestWebSocketEchoThroughProxy(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(previewproxy.UserHeader) != "alice@example.com" {
			http.Error(w, "missing user", http.StatusForbidden)
			return
		}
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
			if err := conn.WriteMessage(mt, append([]byte("echo:"), msg...)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	ip, port := hostPort(t, upstream)

	p, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustURL(t, "http://factory.example.com"),
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			return previewproxy.Target{ID: "p1", WorkItemID: "w1", PodName: pod, PodIP: ip, Port: port, State: work.PreviewReady}, nil
		},
		AuthenticateCookie: func(_ context.Context, pod, val string) (previewproxy.Session, error) {
			if pod == "pod-ws" && val == "ok" {
				return previewproxy.Session{PodName: pod, Name: "alice@example.com"}, nil
			}
			return previewproxy.Session{}, work.ErrNotFound
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, work.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	proxySrv := httptest.NewServer(p)
	defer proxySrv.Close()

	wsURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws"
	hdr := http.Header{
		"Host":   {"pod-ws.previews.example.dev"},
		"Cookie": {previewproxy.CookieName + "=ok"},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		var code int
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("websocket dial failed (status %d): %v", code, err)
	}
	defer conn.Close()

	if err := conn.WriteMessage(websocket.TextMessage, []byte("hello-ws")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "echo:hello-ws" {
		t.Errorf("got %q, want echo:hello-ws", msg)
	}
}

func TestSSEStreamsUnbuffered(t *testing.T) {
	releaseSecond := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush()
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: second\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()
	ip, port := hostPort(t, upstream)

	p, err := previewproxy.New(previewproxy.Config{
		Domain:    "previews.example.dev",
		PublicURL: mustURL(t, "http://factory.example.com"),
		LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
			return previewproxy.Target{ID: "p1", WorkItemID: "w1", PodName: pod, PodIP: ip, Port: port, State: work.PreviewReady}, nil
		},
		AuthenticateCookie: func(_ context.Context, pod, val string) (previewproxy.Session, error) {
			if pod == "pod-sse" && val == "ok" {
				return previewproxy.Session{PodName: pod, Name: "alice@example.com"}, nil
			}
			return previewproxy.Session{}, work.ErrNotFound
		},
		ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
			return previewproxy.CodeExchange{}, work.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	proxySrv := httptest.NewServer(p)
	defer proxySrv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, proxySrv.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "pod-sse.previews.example.dev"
	req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "ok"})

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	lineCh := make(chan string, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "data: ") {
				lineCh <- line
			}
		}
	}()

	select {
	case first := <-lineCh:
		if first != "data: first" {
			t.Fatalf("first event = %q, want data: first", first)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first SSE chunk (proxy buffered response)")
	}

	close(releaseSecond)

	select {
	case second := <-lineCh:
		if second != "data: second" {
			t.Fatalf("second event = %q, want data: second", second)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second SSE chunk")
	}
	wg.Wait()
}

func TestStartingAndEndedPages(t *testing.T) {
	t.Run("starting page auto-refreshes", func(t *testing.T) {
		p, err := previewproxy.New(previewproxy.Config{
			Domain:    "previews.example.dev",
			PublicURL: mustURL(t, "https://factory.example.com"),
			LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
				return previewproxy.Target{
					ID: "p1", WorkItemID: "item-42", Repo: "o/web", Branch: "factory/feat",
					PodName: pod, State: work.PreviewStarting,
				}, nil
			},
			AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
				return previewproxy.Session{Name: "alice"}, nil
			},
			ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
				return previewproxy.CodeExchange{}, work.ErrNotFound
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev/", nil)
		req.Host = "pod-1.previews.example.dev"
		req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "ok"})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		body := rec.Body.String()
		for _, want := range []string{`<meta http-equiv="refresh" content="3">`, "Preview starting", "o/web", "https://factory.example.com/work/item-42"} {
			if !strings.Contains(body, want) {
				t.Errorf("starting body missing %q:\n%s", want, body)
			}
		}
	})

	t.Run("stopped and failed pages return 410 with stop reason and links", func(t *testing.T) {
		for _, tc := range []struct {
			state      string
			stopReason string
			newerURL   string
		}{
			{work.PreviewStopped, "new_commit", "https://pod-2.previews.example.dev"},
			{work.PreviewFailed, "exit status 1", ""},
		} {
			p, err := previewproxy.New(previewproxy.Config{
				Domain:    "previews.example.dev",
				PublicURL: mustURL(t, "https://factory.example.com"),
				LookupPod: func(_ context.Context, pod string) (previewproxy.Target, error) {
					return previewproxy.Target{
						ID: "p1", WorkItemID: "item-42", Repo: "o/web", PodName: pod,
						State: tc.state, StopReason: tc.stopReason,
					}, nil
				},
				AuthenticateCookie: func(context.Context, string, string) (previewproxy.Session, error) {
					return previewproxy.Session{Name: "alice"}, nil
				},
				ExchangeCode: func(context.Context, string, string) (previewproxy.CodeExchange, error) {
					return previewproxy.CodeExchange{}, work.ErrNotFound
				},
				LatestActive: func(context.Context, string, string) (previewproxy.Target, error) {
					if tc.newerURL == "" {
						return previewproxy.Target{}, work.ErrNotFound
					}
					return previewproxy.Target{PodName: "pod-2", URL: tc.newerURL, State: work.PreviewReady}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "https://pod-1.previews.example.dev/", nil)
			req.Host = "pod-1.previews.example.dev"
			req.AddCookie(&http.Cookie{Name: previewproxy.CookieName, Value: "ok"})
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusGone {
				t.Fatalf("state %s: status = %d, want 410", tc.state, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			body := rec.Body.String()
			for _, want := range []string{"Preview ended", tc.stopReason, "https://factory.example.com/work/item-42"} {
				if !strings.Contains(body, want) {
					t.Errorf("ended body missing %q:\n%s", want, body)
				}
			}
			if tc.newerURL != "" && !strings.Contains(body, tc.newerURL) {
				t.Errorf("ended body missing newer preview URL %q:\n%s", tc.newerURL, body)
			}
		}
	})
}
