// Package adapters is the input adapter framework (#7). An input adapter
// turns one source's webhooks (a tracker such as GitHub Issues or Jira) into
// Changes, a vocabulary that names no source: upsert a work item, move it to
// another state, add or remove a dependency, report a pull request. Adapters are the only code that
// knows a source's payloads, headers and words; each lives in its own package
// under internal/adapters and implements Adapter.
//
// The package holds the Adapter interface, Change, Apply, which makes Changes
// through the work service as the adapter's actor, and Limiter, the
// per-minute cap on each source's deliveries. Change, Apply and Limiter have
// no HTTP in them, and the package holds no SQL: the work service stores
// items and the deliveries (inbound_events), and the API's
// POST /webhooks/{source} runs the guards in order (size cap, signature, rate
// limit, replay, parse, apply). The package knows no source itself.
package adapters

import "net/http"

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

	// Transition: the state to move to, and why.
	To     string
	Reason string

	// AddDependency, RemoveDependency: the ExternalID, in the same source,
	// of the item this one is blocked by.
	BlockedBy string

	// Output, and a Transition named by its pull request.
	Pull Pull
}

// Pull is a pull request as the source sees it. Status is work.OutputOpen,
// work.OutputMerged or work.OutputClosed.
type Pull struct {
	Repo   string
	URL    string
	Branch string
	SHA    string
	Status string
}
