// Package auth says who a person or script calling the API is and what it
// may do: the scopes, one per endpoint class, the roles viewer, operator and
// admin that bundle them, and the Principal a credential resolves to. It
// holds no SQL and no HTTP: internal/work stores API tokens and resolves
// them to a Principal, and internal/api requires a scope per route. Worker
// credentials are not principals; they reach only the worker protocol
// (internal/api, work.WorkerPrincipal).
package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Scope is one endpoint class: what a credential needs to call a route.
type Scope string

// The scopes. docs/api.md lists the routes in each.
const (
	// ScopeRead reads everything: work, events, graphs, workers, status,
	// sandbox logs, gate output, doctor.
	ScopeRead Scope = "work:read"
	// ScopeEnqueue creates work (POST /api/v1/work).
	ScopeEnqueue Scope = "work:enqueue"
	// ScopeWrite changes work: transitions, edits, dependencies, replans,
	// completing wait steps, and the claim and report routes a worker run
	// outside the cluster uses.
	ScopeWrite Scope = "work:write"
	// ScopeAdmin manages API tokens, steals work and opens exec sessions in
	// sandboxes (#12).
	ScopeAdmin Scope = "admin"
)

// Scopes returns every scope, sorted.
func Scopes() []Scope { return []Scope{ScopeAdmin, ScopeEnqueue, ScopeRead, ScopeWrite} }

// Role is a named set of scopes. A token is created with a role or with
// scopes; sign-in (#15) will map a person's group to a role.
type Role string

// The roles.
const (
	Viewer   Role = "viewer"
	Operator Role = "operator"
	Admin    Role = "admin"
)

// Roles returns every role, least to most.
func Roles() []Role { return []Role{Viewer, Operator, Admin} }

// Scopes returns the role's scopes, sorted, or nil for an unknown role.
func (r Role) Scopes() []Scope {
	switch r {
	case Viewer:
		return []Scope{ScopeRead}
	case Operator:
		return []Scope{ScopeEnqueue, ScopeRead, ScopeWrite}
	case Admin:
		return Scopes()
	}
	return nil
}

// ErrInvalid is a role or scope that does not exist, or a request for both
// or neither.
var ErrInvalid = errors.New("invalid role or scopes")

// Resolve returns the scopes a token is created with: the role's, or the
// scopes named, sorted and without repeats. Exactly one of role and scopes
// is given.
func Resolve(role string, scopes []string) ([]Scope, error) {
	switch {
	case role != "" && len(scopes) > 0:
		return nil, fmt.Errorf("%w: give a role or scopes, not both", ErrInvalid)
	case role != "":
		s := Role(role).Scopes()
		if s == nil {
			return nil, fmt.Errorf("%w: role %q does not exist; use one of %s", ErrInvalid, role, list(Roles()))
		}
		return s, nil
	case len(scopes) == 0:
		return nil, fmt.Errorf("%w: give a role (%s) or scopes (%s)", ErrInvalid, list(Roles()), list(Scopes()))
	}
	out := make([]Scope, 0, len(scopes))
	for _, s := range scopes {
		if !slices.Contains(Scopes(), Scope(s)) {
			return nil, fmt.Errorf("%w: scope %q does not exist; use any of %s", ErrInvalid, s, list(Scopes()))
		}
		out = append(out, Scope(s))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Principal is a person or script the API has authenticated.
type Principal struct {
	// Name is who work_events record as the actor, such as token:deploy-bot.
	Name   string
	Scopes []Scope
}

// Allows reports whether the principal holds scope s. The zero Principal
// holds none.
func (p Principal) Allows(s Scope) bool { return slices.Contains(p.Scopes, s) }

func list[T ~string](values []T) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return strings.Join(out, ", ")
}
