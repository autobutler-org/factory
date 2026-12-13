package jira_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
)

func deliveryWithID(t *testing.T, file, id string) (*http.Request, []byte) {
	t.Helper()
	r, body := delivery(t, file)
	r.Header.Set("X-Atlassian-Webhook-Identifier", id)
	return r, body
}

// Deliveries through the API reach the work service, once each.
func TestWebhookThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	h := api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{newAdapter()}})
	send := func(file, id string) (result, reason string) {
		t.Helper()
		r, _ := deliveryWithID(t, file, id)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var got struct {
			Result string `json:"result"`
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", file, w.Code, w.Body)
		}
		return got.Result, got.Reason
	}

	if got, _ := send("issue_created_todo.json", "d1"); got != work.InboundApplied {
		t.Fatalf("created in To Do: %s, want applied", got)
	}
	if got, _ := send("issue_created_todo.json", "d1"); got != "replay" {
		t.Fatalf("the same delivery again: %s, want replay", got)
	}
	item, err := svc.GetBySource(ctx, "jira", issueKey)
	if err != nil || item.State != work.Design {
		t.Fatalf("item %+v, %v; want %s in design", item, err, issueKey)
	}
	if got, _ := send("issue_updated_ready.json", "d2"); got != work.InboundApplied {
		t.Fatalf("moved to Ready: %s, want applied", got)
	}
	if item, _ = svc.Get(ctx, item.ID); item.State != work.Ready {
		t.Fatalf("after Ready the item is %s, want ready", item.State)
	}
	if got, _ := send("issue_updated_flagged.json", "d3"); got != work.InboundApplied {
		t.Fatalf("flagged: %s, want applied", got)
	}
	if item, _ = svc.Get(ctx, item.ID); item.State != work.Blocked {
		t.Fatalf("after flag the item is %s, want blocked", item.State)
	}
	if got, _ := send("issue_updated_ready.json", "d4"); got != work.InboundApplied {
		t.Fatalf("unflagged back to Ready: %s, want applied", got)
	}
	if item, _ = svc.Get(ctx, item.ID); item.State != work.Ready {
		t.Fatalf("after unflag the item is %s, want ready", item.State)
	}
	if got, reason := send("issue_updated_unknown_status.json", "d5"); got != work.InboundIgnored || !strings.Contains(reason, "QA Holding") {
		t.Errorf("unknown status: %s (%q), want ignored naming QA Holding", got, reason)
	}
	if got, reason := send("issue_updated_untracked_project.json", "d6"); got != work.InboundIgnored || !strings.Contains(reason, "OTHER") {
		t.Errorf("untracked project: %s (%q), want ignored naming OTHER", got, reason)
	}
	if got, _ := send("issue_deleted.json", "d7"); got != work.InboundApplied {
		t.Fatalf("deleted: %s, want applied", got)
	}
	if item, _ = svc.Get(ctx, item.ID); item.State != work.WontFix {
		t.Errorf("after delete the item is %s, want wont_fix", item.State)
	}
}

// A delivery the server stored but never finished, as a crash leaves it, is
// finished by a replay of its stored headers and payload.
func TestReplayAfterACrash(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	h := api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{newAdapter()}})
	r, body := deliveryWithID(t, "issue_created_todo.json", "d1")
	if _, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: "jira", ID: "d1", Headers: r.Header, Payload: body}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"replay"`) {
		t.Fatalf("redelivery: %d %s, want a replay", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/adapters/jira/deliveries/d1/replay", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result":"applied"`) {
		t.Fatalf("replay: %d %s, want applied", w.Code, w.Body)
	}
	if item, err := svc.GetBySource(ctx, "jira", issueKey); err != nil || item.State != work.Design {
		t.Errorf("item %+v, %v; want %s in design", item, err, issueKey)
	}
}
