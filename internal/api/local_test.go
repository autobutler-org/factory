package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

// TestLocalClaimReleaseAndSteal runs a person's local claim, release and
// steal through the API with the launcher on, where people cannot act as a
// worker, and checks who each event records.
func TestLocalClaimReleaseAndSteal(t *testing.T) {
	ctx := context.Background()
	c, svc := identityServer(t, map[string]sandbox.Identity{})
	_, operator, err := svc.CreateToken(ctx, work.TokenInput{Name: "dev", Scopes: auth.Operator.Scopes(), CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_, admin, err := svc.CreateToken(ctx, work.TokenInput{Name: "boss", Scopes: auth.Admin.Scopes(), CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var it enqueued
	c.do(http.MethodPost, "/api/v1/work", `{"title":"x","repos":["o/r"]}`, &it)
	path := "/api/v1/work/" + it.Item.ID

	var got struct {
		State     string  `json:"state"`
		ClaimedBy *string `json:"claimed_by"`
	}
	if resp := c.as(operator, http.MethodPost, path+"/claim", "", &got); resp.StatusCode != http.StatusOK || got.State != work.InProgress || got.ClaimedBy == nil {
		t.Fatalf("local claim: %d %+v", resp.StatusCode, got)
	}
	var e apiError
	if resp := c.as(operator, http.MethodPost, path+"/claim", "{}", &e); resp.StatusCode != http.StatusConflict || e.Error.Code != "illegal_transition" {
		t.Fatalf("claim again: %d %+v", resp.StatusCode, e)
	}
	if resp := c.as(admin, http.MethodPost, path+"/release", "{}", &e); resp.StatusCode != http.StatusConflict || e.Error.Code != "not_claimant" {
		t.Fatalf("release by someone else: %d %+v", resp.StatusCode, e)
	}
	if resp := c.as(admin, http.MethodPost, path+"/steal", "", &got); resp.StatusCode != http.StatusOK || got.State != work.InProgress {
		t.Fatalf("steal: %d %+v", resp.StatusCode, got)
	}
	if resp := c.as(admin, http.MethodPost, path+"/steal", "", &e); resp.StatusCode != http.StatusConflict || e.Error.Code != "not_stealable" {
		t.Fatalf("steal from yourself: %d %+v", resp.StatusCode, e)
	}
	if resp := c.as(operator, http.MethodPost, path+"/release", `{"reason":"x"}`, &e); resp.StatusCode != http.StatusConflict || e.Error.Code != "not_claimant" {
		t.Fatalf("release by the former holder: %d %+v", resp.StatusCode, e)
	}
	if resp := c.as(admin, http.MethodPost, path+"/release", `{"reason":"giving it back"}`, &got); resp.StatusCode != http.StatusOK || got.State != work.Ready {
		t.Fatalf("release: %d %+v", resp.StatusCode, got)
	}

	events, err := svc.Events(ctx, it.Item.ID)
	if err != nil {
		t.Fatal(err)
	}
	var who []string
	for _, ev := range events[1:] {
		who = append(who, ev.Type+" "+ev.ActorKind+" "+ev.ActorID)
	}
	want := []string{"claimed user token:dev", "stolen user token:boss", "released user token:boss"}
	if len(who) != len(want) {
		t.Fatalf("events %v, want %v", who, want)
	}
	for i := range want {
		if who[i] != want[i] {
			t.Errorf("event %d = %q, want %q", i, who[i], want[i])
		}
	}
}
