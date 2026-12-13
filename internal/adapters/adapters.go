// Package adapters is the input adapter framework (#7). An input adapter
// turns one source's webhooks (a tracker such as GitHub Issues or Jira) into
// Changes, a vocabulary that names no source: upsert a work item, move it to
// another state, add or remove a dependency, report a pull request, report
// a production deployment or a merged revert (#23). Adapters are the only code that
// knows a source's payloads, headers and words; each lives in its own package
// under internal/adapters and implements Adapter.
//
// An adapter may also be a Resolver: it reads one item from its source by
// reference (a tracker URL), with the factory's own credential for that
// source, for the by-reference form of enqueue (#18).
//
// The package holds the Adapter and Resolver interfaces, Change, Apply, which makes Changes
// through the work service as the adapter's actor, and Limiter, the
// per-minute cap on each source's deliveries. Change, Apply and Limiter have
// no HTTP in them, and the package holds no SQL: the work service stores
// items and the deliveries (inbound_events), and the API's
// POST /webhooks/{source} runs the guards in order (size cap, signature, rate
// limit, replay, parse, apply). The package knows no source itself.
package adapters

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// An Adapter authenticates and translates one source's webhooks.
type Adapter interface {
	// Source names the source: the {source} in /webhooks/{source}, and the
	// source of the items the adapter's Changes name.
	Source() string
	// Verify checks that the request came from the source, from its
	// signature over body. It returns an error when it did not. It runs
	// before Parse, so it must not trust anything in body.
	Verify(r *http.Request, body []byte) error
	// Parse returns the delivery's ID, which the source keeps the same when
	// it sends a delivery again, and the Changes it asks for. An event the
	// adapter has no Change for returns no Changes and no error. Parse
	// returns the delivery ID even with an error when it can, so the
	// delivery is stored as rejected. It has no side effects.
	Parse(r *http.Request, body []byte) (deliveryID string, changes []Change, err error)
}

// A Resolver reads one item from its source by reference.
type Resolver interface {
	// Source names the source, as Adapter's does: the source of the item
	// Resolve returns.
	Source() string
	// RefForm describes the references Resolve takes, such as
	// https://github.com/OWNER/REPO/issues/NUMBER, for an error that lists
	// the accepted ones.
	RefForm() string
	// Resolve reads the item ref names and returns it as an Upsert with no
	// State. It returns ErrUnknownRef when ref is not one of its references,
	// an error wrapping work.ErrInvalid when the source has no such item,
	// and one wrapping ErrSourceUnavailable when the source cannot be read.
	Resolve(ctx context.Context, ref string) (Change, error)
}

var (
	// ErrUnknownRef is returned by Resolve for a reference it does not take.
	ErrUnknownRef = errors.New("not a reference this adapter resolves")
	// ErrSourceUnavailable is returned by Resolve when it cannot read the
	// source: no credential, or the source failed.
	ErrSourceUnavailable = errors.New("the source cannot be read")
)

// Change kinds.
const (
	// Upsert creates the item, or refreshes the title, body and URL of the
	// one the source already has, while it is in design or ready.
	Upsert = "upsert"
	// Transition asks to move the item to To, for Reason.
	Transition = "transition"
	// AddDependency records that the item is blocked by BlockedBy.
	AddDependency = "add_dependency"
	// RemoveDependency drops that dependency.
	RemoveDependency = "remove_dependency"
	// Output reports a pull request: opened (or ready for review), merged,
	// or closed without merging, by Pull.Status.
	Output = "output"
	// Deployment reports a deployment that succeeded or failed, by Deploy.
	Deployment = "deployment"
	// Revert reports that a revert of the pull request Pull merged:
	// ExternalURL is the revert, At when it merged.
	Revert = "revert"
	// Ignore does nothing and records Reason on the delivery, so an adapter
	// can explain why it left an event alone (such as an unknown status).
	Ignore = "ignore"
)

// Change is one thing a delivery asks of the factory. A Change names its
// item by ExternalID, the item's ID in the adapter's source. A Transition
// with no ExternalID names it by Pull.URL instead: the item that recorded
// that pull request. The fields a Kind does not use are ignored.
type Change struct {
	Kind       string
	ExternalID string

	// Upsert: the item as the source has it. State is the state of a new
	// item, design or ready (empty is ready); an existing item keeps its own.
	ExternalURL string
	Title       string
	Body        string
	Repos       []string
	State       string

	// Transition and Ignore: the state to move to, and why.
	To     string
	Reason string

	// AddDependency, RemoveDependency: the ExternalID, in the same source,
	// of the item this one is blocked by.
	BlockedBy string

	// Output, Revert, and a Transition named by its pull request.
	Pull Pull

	// Deployment: the deployment.
	Deploy Deploy

	// Revert: when the revert merged.
	At time.Time
}

// Deploy is a deployment as the source reports it. ExternalID is its ID in
// the source; Status is work.DeploySuccess or work.DeployFailure.
type Deploy struct {
	Repo        string
	Environment string
	SHA         string
	Status      string
	StartedAt   *time.Time
	FinishedAt  time.Time
	ExternalID  string
	URL         string
}

// Pull is a pull request as the source sees it. Status is work.OutputOpen,
// work.OutputMerged or work.OutputClosed; MergedAt is when it merged, when
// the source says.
type Pull struct {
	Repo     string
	URL      string
	Branch   string
	SHA      string
	Status   string
	MergedAt *time.Time
}
