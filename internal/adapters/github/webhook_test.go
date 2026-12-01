package github_test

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

// Deliveries through the API reach the work service, once each.
func TestWebhookThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	h := api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{newAdapter()}})
	send := func(event, file, delivery string) string {
		t.Helper()
		r, _ := deliveryWithID(t, event, file, delivery)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var got struct {
			Result string `json:"result"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", event, file, w.Code, w.Body)
		}
		return got.Result
	}

	if got := send("issues", "issues_labeled_ready.json", "d1"); got != work.InboundApplied {
		t.Fatalf("labeled ready: %s, want applied", got)
	}
	if got := send("issues", "issues_labeled_ready.json", "d1"); got != "replay" {
		t.Fatalf("the same delivery again: %s, want replay", got)
	}
	item, err := svc.GetBySource(ctx, "github", issue)
	if err != nil || item.State != work.Ready {
		t.Fatalf("item %+v, %v; want %s in ready", item, err, issue)
	}
	if got := send("issues", "issues_labeled_blocked.json", "d2"); got != work.InboundApplied {
		t.Fatalf("labeled blocked: %s, want applied", got)
	}
	if got := send("issues", "issues_unlabeled_blocked.json", "d3"); got != work.InboundApplied {
		t.Fatalf("unlabeled blocked: %s, want applied", got)
	}
	if item, _ = svc.Get(ctx, item.ID); item.State != work.Ready {
		t.Errorf("after unblocking the item is %s, want ready", item.State)
	}
	if got := send("issues", "issues_edited_untracked.json", "d4"); got != work.InboundIgnored {
		t.Errorf("an edit without a factory label: %s, want ignored", got)
	}
}

func deliveryWithID(t *testing.T, event, file, id string) (*http.Request, []byte) {
	t.Helper()
	r, body := delivery(t, event, file)
	r.Header.Set("X-Github-Delivery", id)
	return r, body
}

// A delivery the server stored but never finished, as a crash leaves it, is
// finished by a replay of its stored headers and payload.
func TestReplayAfterACrash(t *testing.T) {
	ctx := context.Background()
	svc := work.New(dbtest.NewDB(t))
	h := api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{newAdapter()}})
	r, body := deliveryWithID(t, "issues", "issues_labeled_ready.json", "d1")
	if _, err := svc.ReceiveDelivery(ctx, work.Delivery{Source: "github", ID: "d1", Headers: r.Header, Payload: body}); err != nil {
		t.Fatal(err)
	}
	// GitHub's retry is a replay while the delivery is unfinished.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"replay"`) {
		t.Fatalf("redelivery: %d %s, want a replay", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/adapters/github/deliveries/d1/replay", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result":"applied"`) {
		t.Fatalf("replay: %d %s, want applied", w.Code, w.Body)
	}
	if item, err := svc.GetBySource(ctx, "github", issue); err != nil || item.State != work.Ready {
		t.Errorf("item %+v, %v; want %s in ready", item, err, issue)
	}
}
