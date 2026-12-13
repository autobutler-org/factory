package auth_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/autobutler-org/factory/internal/auth"
)

// TestRoles pins what each role may do: each role against each scope.
func TestRoles(t *testing.T) {
	allowed := map[auth.Role][]auth.Scope{
		auth.Viewer:   {auth.ScopeRead},
		auth.Operator: {auth.ScopeRead, auth.ScopeEnqueue, auth.ScopeWrite},
		auth.Admin:    {auth.ScopeRead, auth.ScopeEnqueue, auth.ScopeWrite, auth.ScopeAdmin},
	}
	for role, want := range allowed {
		p := auth.Principal{Name: "p", Scopes: role.Scopes()}
		for _, s := range auth.Scopes() {
			if got := p.Allows(s); got != slices.Contains(want, s) {
				t.Errorf("%s allows %s = %v, want %v", role, s, got, !got)
			}
		}
	}
}

func TestResolve(t *testing.T) {
	tests := []struct {
		name    string
		role    string
		scopes  []string
		want    []auth.Scope
		wantErr bool
	}{
		{name: "role", role: "operator", want: []auth.Scope{auth.ScopeEnqueue, auth.ScopeRead, auth.ScopeWrite}},
		{name: "scopes sorted and deduplicated", scopes: []string{"work:read", "work:enqueue", "work:read"}, want: []auth.Scope{auth.ScopeEnqueue, auth.ScopeRead}},
		{name: "unknown role", role: "root", wantErr: true},
		{name: "unknown scope", scopes: []string{"work:read", "work:delete"}, wantErr: true},
		{name: "empty scope", scopes: []string{""}, wantErr: true},
		{name: "neither", wantErr: true},
		{name: "both", role: "viewer", scopes: []string{"work:read"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := auth.Resolve(tt.role, tt.scopes)
			if tt.wantErr {
				if !errors.Is(err, auth.ErrInvalid) {
					t.Fatalf("Resolve = %v, %v; want ErrInvalid", got, err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("Resolve = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestZeroPrincipalAllowsNothing(t *testing.T) {
	for _, s := range auth.Scopes() {
		if (auth.Principal{}).Allows(s) {
			t.Errorf("the zero principal allows %s", s)
		}
	}
}

func TestPrincipalAllowsSource(t *testing.T) {
	tests := []struct {
		name    string
		sources []string
		source  string
		want    bool
	}{
		{name: "unrestricted allows empty source", source: "", want: true},
		{name: "unrestricted allows any source", source: "github", want: true},
		{name: "restricted allows listed source", sources: []string{"github", "jira"}, source: "jira", want: true},
		{name: "restricted refuses unlisted source", sources: []string{"github", "jira"}, source: "cron", want: false},
		{name: "restricted refuses empty source", sources: []string{"github"}, source: "", want: false},
		{name: "restricted is case-sensitive", sources: []string{"github"}, source: "GitHub", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := auth.Principal{Name: "token:bot", Sources: tt.sources}
			if got := p.AllowsSource(tt.source); got != tt.want {
				t.Errorf("AllowsSource(%q) = %v, want %v", tt.source, got, tt.want)
			}
		})
	}
}

func TestPrincipalAllowsRepos(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		repos   []string
		wantBad string
		wantOK  bool
	}{
		{name: "unrestricted allows empty repos", repos: nil, wantOK: true},
		{name: "unrestricted allows any repo", repos: []string{"o/a", "x/b"}, wantOK: true},
		{name: "restricted refuses empty slice", allowed: []string{"o/a"}, repos: nil, wantBad: "", wantOK: false},
		{name: "restricted refuses empty string repo", allowed: []string{"o/a"}, repos: []string{""}, wantBad: "", wantOK: false},
		{name: "restricted allows exact match", allowed: []string{"o/a", "o/b"}, repos: []string{"o/a"}, wantOK: true},
		{name: "restricted allows multiple matching repos", allowed: []string{"o/a", "o/b"}, repos: []string{"o/b", "o/a"}, wantOK: true},
		{name: "restricted matches case-insensitively", allowed: []string{"autobutler-org/quark"}, repos: []string{"Autobutler-Org/Quark"}, wantOK: true},
		{name: "restricted returns first disallowed repo", allowed: []string{"o/a"}, repos: []string{"o/a", "o/b", "o/c"}, wantBad: "o/b", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := auth.Principal{Name: "token:bot", Repos: tt.allowed}
			bad, ok := p.AllowsRepos(tt.repos)
			if bad != tt.wantBad || ok != tt.wantOK {
				t.Errorf("AllowsRepos(%v) = (%q, %v), want (%q, %v)", tt.repos, bad, ok, tt.wantBad, tt.wantOK)
			}
		})
	}
}
