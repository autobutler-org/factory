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

func TestListWorkMine(t *testing.T) {
	ctx := context.Background()
	c, svc := identityServer(t, map[string]sandbox.Identity{})
	_, alice, err := svc.CreateToken(ctx, work.TokenInput{Name: "alice", Scopes: auth.Operator.Scopes(), CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_, bob, err := svc.CreateToken(ctx, work.TokenInput{Name: "bob", Scopes: auth.Operator.Scopes(), CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var itemA, itemB enqueued
	c.do(http.MethodPost, "/api/v1/work", `{"title":"a","repos":["o/r"]}`, &itemA)
	c.do(http.MethodPost, "/api/v1/work", `{"title":"b","repos":["o/r"]}`, &itemB)

	// Before claiming anything, mine=true returns an empty list.
	var list struct {
		Items []item `json:"items"`
	}
	if resp := c.as(alice, http.MethodGet, "/api/v1/work?mine=true", "", &list); resp.StatusCode != http.StatusOK || len(list.Items) != 0 {
		t.Fatalf("alice before claim: %d %+v, want 200 empty", resp.StatusCode, list)
	}

	if resp := c.as(alice, http.MethodPost, "/api/v1/work/"+itemA.Item.ID+"/claim", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("alice claim: %d", resp.StatusCode)
	}
	if resp := c.as(bob, http.MethodPost, "/api/v1/work/"+itemB.Item.ID+"/claim", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob claim: %d", resp.StatusCode)
	}

	list.Items = nil
	if resp := c.as(alice, http.MethodGet, "/api/v1/work?mine=true", "", &list); resp.StatusCode != http.StatusOK || len(list.Items) != 1 || list.Items[0].ID != itemA.Item.ID {
		t.Errorf("alice mine=true: %d %+v, want [%s]", resp.StatusCode, list.Items, itemA.Item.ID)
	}
	list.Items = nil
	if resp := c.as(bob, http.MethodGet, "/api/v1/work?mine=true", "", &list); resp.StatusCode != http.StatusOK || len(list.Items) != 1 || list.Items[0].ID != itemB.Item.ID {
		t.Errorf("bob mine=true: %d %+v, want [%s]", resp.StatusCode, list.Items, itemB.Item.ID)
	}
	list.Items = nil
	if resp := c.as(alice, http.MethodGet, "/api/v1/work?mine=false", "", &list); resp.StatusCode != http.StatusOK || len(list.Items) != 2 {
		t.Errorf("alice mine=false: %d %+v, want both items", resp.StatusCode, list.Items)
	}

	var e apiError
	if resp := c.as(alice, http.MethodGet, "/api/v1/work?mine=yes", "", &e); resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != "invalid_request" {
		t.Errorf("mine=yes: %d %+v, want 422 invalid_request", resp.StatusCode, e.Error)
	}
	e = apiError{}
	if resp := c.as(alice, http.MethodGet, "/api/v1/work?mine=true&claimed_by=00000000-0000-4000-8000-000000000001", "", &e); resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != "invalid_request" {
		t.Errorf("mine=true with claimed_by: %d %+v, want 422 invalid_request", resp.StatusCode, e.Error)
	}
}
