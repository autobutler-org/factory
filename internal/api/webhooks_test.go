package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testSecret = "hook-secret"

// testAdapter signs with a shared secret in X-Test-Signature. Its payload is
// {"delivery": "...", "changes": [...]}; "bad" as the delivery is a parse
// error until fixed is set, and a payload that is not JSON is a parse error
// with no delivery ID.
type testAdapter struct {
	parsed *int
	fixed  *bool
}

func (testAdapter) Source() string { return "test" }

func (testAdapter) Verify(r *http.Request, _ []byte) error {
	if r.Header.Get("X-Test-Signature") != testSecret {
		return errors.New("bad signature")
	}
	return nil
}

func (a testAdapter) Parse(_ *http.Request, body []byte) (string, []adapters.Change, error) {
	*a.parsed++
	var p struct {
		Delivery string            `json:"delivery"`
		Changes  []adapters.Change `json:"changes"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return "", nil, err
	}
	if p.Delivery == "bad" && !*a.fixed {
		return p.Delivery, nil, errors.New("unsupported payload")
	}
	return p.Delivery, p.Changes, nil
}

type hooks struct {
	t      *testing.T
	pool   *pgxpool.Pool
	srv    *httptest.Server
	parsed int
	fixed  bool
}

func newHooks(t *testing.T, rate int) *hooks {
	t.Helper()
	h := &hooks{t: t, pool: dbtest.NewDB(t)}
	h.start(rate)
	return h
}

// start serves a new API on the same database, as a restarted server would.
func (h *hooks) start(rate int) {
	if h.srv != nil {
		h.srv.Close()
	}
	h.srv = httptest.NewServer(api.New(api.Config{
		Work: work.New(h.pool), Ready: func(context.Context) error { return nil }, Token: token,
		Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{testAdapter{parsed: &h.parsed, fixed: &h.fixed}}, WebhookRate: rate,
	}))
	h.t.Cleanup(h.srv.Close)
}

type hookAnswer struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
	Error  struct {
		Code string `json:"code"`
	} `json:"error"`
}

func (h *hooks) post(path, signature, body string) (int, hookAnswer) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("X-Test-Signature", signature)
	req.Header.Set("Authorization", "Bearer not-stored")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var a hookAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		h.t.Fatalf("POST %s: decode %q: %v", path, raw, err)
	}
	return resp.StatusCode, a
}

func (h *hooks) stored() int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM inbound_events`).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

const upsertOne = `{"delivery": "d1", "changes": [{"Kind": "upsert", "ExternalID": "o/r#1", "Title": "one", "State": "design"}]}`

func TestWebhookGuards(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		signature  string
		body       string
		wantStatus int
		wantCode   string
		wantParsed int
		wantStored int
	}{
		{"unknown source", "/webhooks/nope", testSecret, upsertOne, http.StatusNotFound, "not_found", 0, 0},
		{"too large", "/webhooks/test", testSecret, strings.Repeat("x", api.MaxBodyBytes+1), http.StatusRequestEntityTooLarge, "body_too_large", 0, 0},
		{"bad signature", "/webhooks/test", "wrong", upsertOne, http.StatusUnauthorized, "bad_signature", 0, 0},
		{"no delivery ID", "/webhooks/test", testSecret, "not json", http.StatusBadRequest, "malformed_request", 1, 0},
		{"parse error", "/webhooks/test", testSecret, `{"delivery": "bad"}`, http.StatusBadRequest, "malformed_request", 1, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHooks(t, 0)
			status, a := h.post(tc.path, tc.signature, tc.body)
			if status != tc.wantStatus || a.Error.Code != tc.wantCode {
				t.Errorf("answer %d %q, want %d %q", status, a.Error.Code, tc.wantStatus, tc.wantCode)
			}
			if h.parsed != tc.wantParsed {
				t.Errorf("parsed %d times, want %d", h.parsed, tc.wantParsed)
			}
			if n := h.stored(); n != tc.wantStored {
				t.Errorf("%d deliveries stored, want %d", n, tc.wantStored)
			}
		})
	}
}

func TestWebhookRejectedIsStored(t *testing.T) {
	h := newHooks(t, 0)
	h.post("/webhooks/test", testSecret, `{"delivery": "bad"}`)
	var result, reason, headers string
	if err := h.pool.QueryRow(context.Background(), `SELECT result, error, headers::text FROM inbound_events WHERE delivery_id = 'bad'`).
		Scan(&result, &reason, &headers); err != nil {
		t.Fatal(err)
	}
	if result != work.InboundRejected || !strings.Contains(reason, "unsupported payload") {
		t.Errorf("stored %q %q, want rejected with the parse error", result, reason)
	}
	if strings.Contains(headers, "not-stored") || !strings.Contains(headers, "X-Test-Signature") {
		t.Errorf("stored headers %s: want the sender's headers without Authorization", headers)
	}
}

func TestWebhookRateLimit(t *testing.T) {
	h := newHooks(t, 2)
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		body := `{"delivery": "d` + string(rune('a'+i)) + `"}`
		if status, _ := h.post("/webhooks/test", testSecret, body); status != want {
			t.Errorf("delivery %d: status %d, want %d", i+1, status, want)
		}
	}
	// A bad signature does not spend the budget, so it is still a 401.
	if status, _ := h.post("/webhooks/test", "wrong", upsertOne); status != http.StatusUnauthorized {
		t.Errorf("bad signature over the limit: status %d, want 401", status)
	}
	if h.parsed != 2 {
		t.Errorf("parsed %d times, want 2: the limited delivery is not parsed", h.parsed)
	}
}

func TestWebhookAppliesOnce(t *testing.T) {
	ctx := context.Background()
	h := newHooks(t, 0)
	status, a := h.post("/webhooks/test", testSecret, upsertOne)
	if status != http.StatusOK || a.Result != work.InboundApplied {
		t.Fatalf("first delivery: %d %+v, want 200 applied", status, a)
	}
	svc := work.New(h.pool)
	item, err := svc.GetBySource(ctx, "test", "o/r#1")
	if err != nil || item.Title != "one" || item.State != work.Design {
		t.Fatalf("item %+v, %v; want o/r#1 in design", item, err)
	}

	// Again, on the same server and after a restart.
	for _, restart := range []bool{false, true} {
		if restart {
			h.start(0)
		}
		status, a := h.post("/webhooks/test", testSecret, upsertOne)
		if status != http.StatusOK || a.Result != "replay" {
			t.Errorf("repeat (restart %v): %d %+v, want 200 replay", restart, status, a)
		}
	}
	events, err := svc.Events(ctx, item.ID)
	if err != nil || len(events) != 1 {
		t.Errorf("%d events, %v; want the one created event", len(events), err)
	}
}

func TestWebhookIgnoredIsNotAnError(t *testing.T) {
	h := newHooks(t, 0)
	h.post("/webhooks/test", testSecret, upsertOne)
	// design to completed is not a move the state machine allows.
	status, a := h.post("/webhooks/test", testSecret,
		`{"delivery": "d2", "changes": [{"Kind": "transition", "ExternalID": "o/r#1", "To": "completed"}]}`)
	if status != http.StatusOK || a.Result != work.InboundIgnored || !strings.Contains(a.Reason, "illegal transition") {
		t.Fatalf("got %d %+v, want 200 ignored with the reason", status, a)
	}
	var result, reason string
	if err := h.pool.QueryRow(context.Background(), `SELECT result, error FROM inbound_events WHERE delivery_id = 'd2'`).Scan(&result, &reason); err != nil {
		t.Fatal(err)
	}
	if result != work.InboundIgnored || reason != a.Reason {
		t.Errorf("stored %q %q, want ignored with %q", result, reason, a.Reason)
	}
}

func (h *hooks) replay(source, id string, authorized bool) (int, hookAnswer) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+"/api/v1/adapters/"+source+"/deliveries/"+id+"/replay", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if authorized {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var a hookAnswer
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		h.t.Fatal(err)
	}
	return resp.StatusCode, a
}

func TestReplay(t *testing.T) {
	ctx := context.Background()
	h := newHooks(t, 0)
	svc := work.New(h.pool)
	rejected := `{"delivery": "bad", "changes": [{"Kind": "upsert", "ExternalID": "o/r#1", "Title": "one"}]}`
	if status, _ := h.post("/webhooks/test", testSecret, rejected); status != http.StatusBadRequest {
		t.Fatalf("the unreadable delivery: status %d, want 400", status)
	}
	// A server that died while applying a delivery leaves it unprocessed.
	crashed := `{"delivery": "crashed", "changes": [{"Kind": "upsert", "ExternalID": "o/r#2", "Title": "two"}]}`
	if _, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: "test", ID: "crashed", Headers: map[string][]string{"X-Test-Signature": {"stale"}}, Payload: []byte(crashed)}); err != nil {
		t.Fatal(err)
	}

	if status, a := h.replay("test", "bad", false); status != http.StatusUnauthorized {
		t.Errorf("without the token: %d %+v, want 401", status, a)
	}
	if status, a := h.replay("test", "bad", true); status != http.StatusOK || a.Result != work.InboundRejected {
		t.Errorf("replay before the fix: %d %+v, want 200 rejected", status, a)
	}
	h.fixed = true
	for _, id := range []string{"bad", "crashed"} {
		// The stored signature is not checked again: it was when the delivery came.
		if status, a := h.replay("test", id, true); status != http.StatusOK || a.Result != work.InboundApplied {
			t.Errorf("replay %s: %d %+v, want 200 applied", id, status, a)
		}
	}
	for _, ext := range []string{"o/r#1", "o/r#2"} {
		if _, err := svc.GetBySource(ctx, "test", ext); err != nil {
			t.Errorf("%s after the replay: %v", ext, err)
		}
	}
	if status, a := h.replay("test", "bad", true); status != http.StatusOK || a.Result != work.InboundIgnored {
		t.Errorf("replay of an applied delivery: %d %+v, want 200 ignored (nothing to change)", status, a)
	}
	if status, a := h.replay("test", "nope", true); status != http.StatusNotFound || a.Error.Code != "not_found" {
		t.Errorf("unknown delivery: %d %+v, want 404 not_found", status, a)
	}
	if status, a := h.replay("jira", "bad", true); status != http.StatusServiceUnavailable || a.Error.Code != "adapter_not_configured" {
		t.Errorf("source with no adapter: %d %+v, want 503 adapter_not_configured", status, a)
	}
}

func TestListDeliveriesValidation(t *testing.T) {
	handler := api.New(api.Config{
		Work:   work.New(nil),
		Ready:  func(context.Context) error { return nil },
		Token:  token,
		Logger: slog.New(slog.DiscardHandler),
	})
	t.Run("unauthorized", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/adapters/deliveries", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body = %s", rec.Code, rec.Body.String())
		}
	})
	cases := []struct {
		name     string
		query    string
		wantCode string
	}{
		{"zero limit", "limit=0", "invalid_request"},
		{"negative limit", "limit=-5", "invalid_request"},
		{"non-numeric limit", "limit=abc", "invalid_request"},
		{"unknown result", "result=bogus", "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/adapters/deliveries?"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body = %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Error.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", body.Error.Code, tc.wantCode)
			}
		})
	}
}

func TestListDeliveries(t *testing.T) {
	ctx := context.Background()
	h := newHooks(t, 0)
	svc := work.New(h.pool)

	type deliveriesResp struct {
		Adapters   []string               `json:"adapters"`
		Deliveries []work.DeliverySummary `json:"deliveries"`
	}
	fetch := func(query string, authorized bool) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, h.srv.URL+"/api/v1/adapters/deliveries"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorized {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// Unauthenticated is rejected.
	if status, _ := fetch("", false); status != http.StatusUnauthorized {
		t.Fatalf("without token: status = %d, want 401", status)
	}

	// Empty state returns sorted adapters (configured + api) and [] (never null).
	status, raw := fetch("", true)
	if status != http.StatusOK {
		t.Fatalf("empty list: status = %d, body = %s", status, raw)
	}
	if !strings.Contains(string(raw), `"deliveries":[]`) {
		t.Errorf("empty deliveries JSON = %s, want [] not null", raw)
	}
	var empty deliveriesResp
	if err := json.Unmarshal(raw, &empty); err != nil {
		t.Fatal(err)
	}
	if len(empty.Adapters) != 2 || empty.Adapters[0] != "api" || empty.Adapters[1] != "test" {
		t.Errorf("adapters = %v, want [api test]", empty.Adapters)
	}

	// Seed deliveries across sources and results, including one still processing.
	if status, _ := h.post("/webhooks/test", testSecret, upsertOne); status != http.StatusOK {
		t.Fatalf("seed webhook: status %d", status)
	}
	if status, _ := h.post("/webhooks/test", testSecret, `{"delivery": "bad"}`); status != http.StatusBadRequest {
		t.Fatalf("seed rejected webhook: status %d", status)
	}
	if _, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: "api", ID: "work-1", Payload: []byte("{}"), Actor: "user/alice"}); err != nil {
		t.Fatal(err)
	}

	status, raw = fetch("", true)
	if status != http.StatusOK {
		t.Fatalf("list: status = %d, body = %s", status, raw)
	}
	if strings.Contains(string(raw), `"headers"`) || strings.Contains(string(raw), `"payload"`) {
		t.Errorf("list response leaked headers or payload: %s", raw)
	}
	var got deliveriesResp
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Deliveries) != 3 {
		t.Fatalf("got %d deliveries, want 3: %+v", len(got.Deliveries), got.Deliveries)
	}
	if got.Deliveries[0].DeliveryID != "work-1" || got.Deliveries[0].Result != work.InboundProcessing || got.Deliveries[0].Actor != "user/alice" {
		t.Errorf("first = %+v, want work-1 processing", got.Deliveries[0])
	}
	if got.Deliveries[1].DeliveryID != "bad" || got.Deliveries[1].Result != work.InboundRejected {
		t.Errorf("second = %+v, want bad rejected", got.Deliveries[1])
	}
	if got.Deliveries[2].DeliveryID != "d1" || got.Deliveries[2].Result != work.InboundApplied {
		t.Errorf("third = %+v, want d1 applied", got.Deliveries[2])
	}

	// Filtering by source, result, and limit.
	status, raw = fetch("?source=test&result=rejected", true)
	if status != http.StatusOK {
		t.Fatalf("filtered: status = %d, body = %s", status, raw)
	}
	var filtered deliveriesResp
	if err := json.Unmarshal(raw, &filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Deliveries) != 1 || filtered.Deliveries[0].DeliveryID != "bad" {
		t.Errorf("filtered = %+v, want [bad]", filtered.Deliveries)
	}

	status, raw = fetch("?limit=1", true)
	if status != http.StatusOK {
		t.Fatalf("limited: status = %d, body = %s", status, raw)
	}
	var limited deliveriesResp
	if err := json.Unmarshal(raw, &limited); err != nil {
		t.Fatal(err)
	}
	if len(limited.Deliveries) != 1 || limited.Deliveries[0].DeliveryID != "work-1" {
		t.Errorf("limited = %+v, want [work-1]", limited.Deliveries)
	}
}
