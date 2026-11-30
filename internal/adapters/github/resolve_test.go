package github_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/codehost/fakegh"
	"github.com/autobutler-org/factory/internal/work"
)

func TestResolve(t *testing.T) {
	gh := fakegh.New(t, "autobutler-org/quark", "ghs_issues")
	gh.SeedIssue(fakegh.Issue{Number: 123, Title: "add null check to the importer", Body: "it panics on empty rows"})
	var minted []string
	a := github.New(github.Config{API: gh.URL, Token: func(_ context.Context, repo string) (string, error) {
		minted = append(minted, repo)
		return "ghs_issues", nil
	}})
	var _ adapters.Resolver = a

	got, err := a.Resolve(t.Context(), "https://github.com/autobutler-org/quark/issues/123")
	want := adapters.Change{
		Kind: adapters.Upsert, ExternalID: "autobutler-org/quark#123", ExternalURL: "https://github.com/autobutler-org/quark/issues/123",
		Title: "add null check to the importer", Body: "it panics on empty rows", Repos: []string{"autobutler-org/quark"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Resolve = %+v, %v; want %+v", got, err, want)
	}
	if !reflect.DeepEqual(minted, []string{"autobutler-org/quark"}) {
		t.Errorf("tokens minted for %v, want the issue's repository", minted)
	}

	if _, err := a.Resolve(t.Context(), "https://github.com/autobutler-org/quark/issues/9"); !errors.Is(err, work.ErrInvalid) {
		t.Errorf("an issue GitHub does not have: %v, want work.ErrInvalid", err)
	}
	for _, ref := range []string{
		"autobutler-org/quark#123",
		"https://github.com/autobutler-org/quark/pull/123",
		"https://example.com/autobutler-org/quark/issues/123",
		"https://jira.example.com/browse/ABC-1",
	} {
		if _, err := a.Resolve(t.Context(), ref); !errors.Is(err, adapters.ErrUnknownRef) {
			t.Errorf("Resolve(%q) = %v, want adapters.ErrUnknownRef", ref, err)
		}
	}

	broken := github.New(github.Config{API: gh.URL, Token: func(context.Context, string) (string, error) {
		return "", errors.New("the App is not installed")
	}})
	if _, err := broken.Resolve(t.Context(), "https://github.com/autobutler-org/quark/issues/123"); !errors.Is(err, adapters.ErrSourceUnavailable) {
		t.Errorf("no token: %v, want adapters.ErrSourceUnavailable", err)
	}
}
