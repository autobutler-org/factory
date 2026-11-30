package github_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// Recorded deployment_status deliveries create deployments and attribute
// the outputs merged before them, in either order of arrival.
func TestDeploymentsThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"merged, then deployed", []string{"issue", "opened", "merged", "staging", "deployed"}},
		{"deployed, then seen merged", []string{"issue", "opened", "staging", "deployed", "merged"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := work.New(dbtest.NewDB(t))
			h := api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Adapters: []adapters.Adapter{newAdapter()}})
			deliveries := map[string][2]string{
				"issue":    {"issues", "issues_labeled_ready.json"},
				"opened":   {"pull_request", "pull_request_opened.json"},
				"merged":   {"pull_request", "pull_request_closed_merged.json"},
				"staging":  {"deployment_status", "deployment_status_staging.json"},
				"deployed": {"deployment_status", "deployment_status_success.json"},
			}
			for _, name := range tc.order {
				r, _ := deliveryWithID(t, deliveries[name][0], deliveries[name][1], name)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				want := work.InboundApplied
				if name == "staging" {
					want = work.InboundIgnored
				}
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result":"`+want+`"`) {
					t.Fatalf("%s: %d %s, want %s", name, w.Code, w.Body, want)
				}
			}
			item, err := svc.GetBySource(ctx, "github", issue)
			if err != nil {
				t.Fatal(err)
			}
			from := time.Date(2021, 2, 1, 0, 0, 0, 0, time.UTC)
			r, err := svc.Metrics(ctx, "Codertocat/Hello-World", from, from.AddDate(0, 1, 0), "")
			if err != nil {
				t.Fatal(err)
			}
			m := r.Total
			if m.Deployments != 1 || m.Segments["release"] == nil || len(m.Items) != 1 || m.Items[0] != item.ID {
				t.Errorf("metrics = %+v, want the production deployment shipping %s's pull request", m, item.ID)
			}
			// Merged 2019-05-15T15:20:56Z, deployed 2021-02-18T09:47:16Z.
			want := time.Date(2021, 2, 18, 9, 47, 16, 0, time.UTC).Sub(time.Date(2019, 5, 15, 15, 20, 56, 0, time.UTC)).Seconds()
			if got := m.Segments["release"].Median; got != want {
				t.Errorf("release segment = %v, want %v", got, want)
			}
		})
	}
}
