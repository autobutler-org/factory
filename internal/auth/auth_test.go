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
