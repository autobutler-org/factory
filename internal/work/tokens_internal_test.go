package work

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/db"
)

func TestNormalizeTokenLimits(t *testing.T) {
	t.Run("sources trim sort deduplicate", func(t *testing.T) {
		got, err := normalizeTokenSources([]string{" jira ", "github", "jira", "api"})
		if err != nil {
			t.Fatalf("normalizeTokenSources: %v", err)
		}
		want := []string{"api", "github", "jira"}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("sources empty returns non-nil empty slice", func(t *testing.T) {
		got, err := normalizeTokenSources(nil)
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("got %#v, %v; want []string{}", got, err)
		}
	})
	t.Run("repos trim sort deduplicate case-insensitively", func(t *testing.T) {
		got, err := normalizeTokenRepos([]string{" autobutler-org/quark ", "Autobutler-Org/Quark", "autobutler-org/factory"})
		if err != nil {
			t.Fatalf("normalizeTokenRepos: %v", err)
		}
		want := []string{"autobutler-org/factory", "Autobutler-Org/Quark"}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("repos empty returns non-nil empty slice", func(t *testing.T) {
		got, err := normalizeTokenRepos(nil)
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("got %#v, %v; want []string{}", got, err)
		}
	})
}

func TestTokenViewEmptyLimitsMarshalAsJSONArrays(t *testing.T) {
	view := tokenView(db.ApiToken{ID: "id1", Name: "bot", Scopes: []string{"work:read"}})
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"sources":[]`) || !strings.Contains(s, `"repos":[]`) {
		t.Errorf("marshaled = %s, want empty JSON arrays for sources and repos", s)
	}
}
