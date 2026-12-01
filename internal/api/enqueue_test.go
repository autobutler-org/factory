package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newEnqueueServer serves the API on its own database with the owners
// allowlist set, and returns the database too.
func newEnqueueServer(t *testing.T, owners ...string) (*client, *pgxpool.Pool) {
	t.Helper()
	pool := dbtest.NewDB(t)
	srv := httptest.NewServer(api.New(api.Config{
		Work: work.New(pool), Ready: func(context.Context) error { return nil }, Token: token,
		Logger: slog.New(slog.DiscardHandler), RepoOwners: owners,
	}))
	t.Cleanup(srv.Close)
	return &client{t: t, srv: srv}, pool
}

type inboundRow struct {
	ID, Actor, Result, Reason string
}

// inbound returns the API's inbound_events rows, oldest first.
func inbound(t *testing.T, pool *pgxpool.Pool) []inboundRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT delivery_id, actor, coalesce(result, ''), error FROM inbound_events WHERE source = 'api' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []inboundRow
	for rows.Next() {
		var r inboundRow
		if err := rows.Scan(&r.ID, &r.Actor, &r.Result, &r.Reason); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestEnqueueIsRecordedLikeADelivery(t *testing.T) {
	c, pool := newEnqueueServer(t)
	body := `{"source":"cron","external_id":"nightly-1","title":"nightly"}`
	c.enqueue(body)
	c.enqueue(body)
	if resp := c.do(http.MethodPost, "/api/v1/work", `{}`, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no title: %d, want 422", resp.StatusCode)
	}
	if resp := c.do(http.MethodPost, "/api/v1/work", `{`, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed: %d, want 400", resp.StatusCode)
	}
	rows := inbound(t, pool)
	want := []string{work.InboundApplied, work.InboundIgnored, work.InboundRejected, work.InboundRejected}
	if len(rows) != len(want) {
		t.Fatalf("%d inbound rows, want %d: %+v", len(rows), len(want), rows)
	}
	for i, r := range rows {
		if r.Result != want[i] || r.Actor != "user/shared-token" || !strings.HasPrefix(r.ID, "work-") {
			t.Errorf("row %d: %+v, want result %s by user/shared-token with a work- ID", i, r, want[i])
		}
	}
	if rows[1].Reason != "nothing to change" || !strings.Contains(rows[2].Reason, "title is required") {
		t.Errorf("reasons: %q, %q", rows[1].Reason, rows[2].Reason)
	}

	// factory adapters replay covers API calls: the first one, again.
	var replayed struct{ Result, Reason string }
	if resp := c.do(http.MethodPost, "/api/v1/adapters/api/deliveries/"+rows[0].ID+"/replay", "", &replayed); resp.StatusCode != http.StatusOK ||
		replayed.Result != work.InboundIgnored || replayed.Reason != "nothing to change" {
		t.Errorf("replay: %d %+v, want 200 ignored, nothing to change", resp.StatusCode, replayed)
	}
	if resp := c.do(http.MethodPost, "/api/v1/adapters/api/deliveries/"+rows[2].ID+"/replay", "", &replayed); resp.StatusCode != http.StatusOK ||
		replayed.Result != work.InboundRejected {
		t.Errorf("replay of the invalid call: %d %+v, want 200 rejected", resp.StatusCode, replayed)
	}
	var list struct {
		Items []item `json:"items"`
	}
	c.do(http.MethodGet, "/api/v1/work", "", &list)
	if len(list.Items) != 1 {
		t.Errorf("%d items after the replays, want 1", len(list.Items))
	}
}

type batchResult struct {
	Index   int    `json:"index"`
	Status  int    `json:"status"`
	Item    item   `json:"item"`
	Created bool   `json:"created"`
	Changed bool   `json:"changed"`
	Reason  string `json:"reason"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type batchAnswer struct {
	Results []batchResult `json:"results"`
}

func TestEnqueueBatch(t *testing.T) {
	c, pool := newEnqueueServer(t)
	body := `{"items": [
		{"title": "one"},
		{"body": "no title"},
		{"title": "three", "colour": "red"},
		{"source": "github", "external_id": "o/r#4", "title": "four", "state": "design"}
	]}`
	var a batchAnswer
	if resp := c.do(http.MethodPost, "/api/v1/work:batch", body, &a, "Idempotency-Key", "b1"); resp.StatusCode != http.StatusOK {
		t.Fatalf("batch: %d, want 200", resp.StatusCode)
	}
	if len(a.Results) != 4 {
		t.Fatalf("%d results, want 4: %+v", len(a.Results), a)
	}
	for i, want := range []struct {
		status int
		code   string
	}{{http.StatusCreated, ""}, {http.StatusUnprocessableEntity, "invalid_request"}, {http.StatusBadRequest, "malformed_request"}, {http.StatusCreated, ""}} {
		r := a.Results[i]
		code := ""
		if r.Error != nil {
			code = r.Error.Code
		}
		if r.Index != i || r.Status != want.status || code != want.code {
			t.Errorf("result %d: %+v, want index %d, %d %q", i, r, i, want.status, want.code)
		}
	}
	if a.Results[3].Item.State != work.Design || !a.Results[0].Created {
		t.Errorf("created items: %+v", a.Results)
	}

	// The same batch with the same key creates nothing new.
	var again batchAnswer
	c.do(http.MethodPost, "/api/v1/work:batch", body, &again, "Idempotency-Key", "b1")
	if again.Results[0].Status != http.StatusOK || again.Results[0].Item.ID != a.Results[0].Item.ID || again.Results[3].Item.ID != a.Results[3].Item.ID {
		t.Errorf("retried batch: %+v, want the first items with 200", again.Results)
	}
	var list struct {
		Items []item `json:"items"`
	}
	c.do(http.MethodGet, "/api/v1/work", "", &list)
	if len(list.Items) != 2 {
		t.Errorf("%d items, want 2", len(list.Items))
	}

	rows := inbound(t, pool)
	if len(rows) != 2 || rows[0].Result != work.InboundApplied || !strings.HasPrefix(rows[0].ID, "batch-") ||
		!strings.Contains(rows[0].Reason, "item 1:") || !strings.Contains(rows[0].Reason, "item 2:") {
		t.Fatalf("inbound rows: %+v, want one applied batch row per call naming the invalid items", rows)
	}
	if rows[1].Result != work.InboundIgnored {
		t.Errorf("retried batch row: %+v, want ignored", rows[1])
	}
	var replayed struct{ Result string }
	if resp := c.do(http.MethodPost, "/api/v1/adapters/api/deliveries/"+rows[0].ID+"/replay", "", &replayed); resp.StatusCode != http.StatusOK || replayed.Result != work.InboundIgnored {
		t.Errorf("replay of the batch: %d %+v, want 200 ignored", resp.StatusCode, replayed)
	}
}

func TestEnqueueBatchLimits(t *testing.T) {
	c, _ := newEnqueueServer(t)
	items := make([]string, 101)
	for i := range items {
		items[i] = fmt.Sprintf(`{"title":"t%d"}`, i)
	}
	for name, body := range map[string]string{
		"empty":    `{"items": []}`,
		"too many": `{"items": [` + strings.Join(items, ",") + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var e apiError
			if resp := c.do(http.MethodPost, "/api/v1/work:batch", body, &e); resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != "invalid_request" {
				t.Errorf("%d %+v, want 422 invalid_request", resp.StatusCode, e)
			}
		})
	}
	var e apiError
	if resp := c.do(http.MethodPost, "/api/v1/work:batch", `{"items": [], "extra": 1}`, &e); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d, want 400", resp.StatusCode)
	}
}

func TestEnqueueReposAllowlist(t *testing.T) {
	c, _ := newEnqueueServer(t, "autobutler-org")
	var e apiError
	resp := c.do(http.MethodPost, "/api/v1/work", `{"title":"t","repos":["autobutler-org/quark","elsewhere/quark"]}`, &e)
	if resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != "invalid_request" || !strings.Contains(e.Error.Message, "elsewhere/quark") {
		t.Errorf("repo outside the allowlist: %d %+v, want 422 naming it", resp.StatusCode, e)
	}
	if resp := c.do(http.MethodPost, "/api/v1/work", `{"title":"t","repos":["no-owner"]}`, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("repo with no owner: %d, want 422", resp.StatusCode)
	}
	if resp := c.do(http.MethodPost, "/api/v1/work", `{"title":"t","repos":["Autobutler-Org/quark"]}`, nil); resp.StatusCode != http.StatusCreated {
		t.Errorf("repo on the allowlist, in another case: %d, want 201", resp.StatusCode)
	}
	var a batchAnswer
	c.do(http.MethodPost, "/api/v1/work:batch", `{"items": [{"title":"a","repos":["elsewhere/x"]}]}`, &a)
	if len(a.Results) != 1 || a.Results[0].Status != http.StatusUnprocessableEntity {
		t.Errorf("batch item outside the allowlist: %+v, want 422", a.Results)
	}

	open, _ := newEnqueueServer(t)
	if resp := open.do(http.MethodPost, "/api/v1/work", `{"title":"t","repos":["elsewhere/quark"]}`, nil); resp.StatusCode != http.StatusCreated {
		t.Errorf("no allowlist configured: %d, want 201", resp.StatusCode)
	}
}
