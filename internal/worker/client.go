package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/codehost"
	"go.opentelemetry.io/otel/propagation"
)

// ErrLost matches an error that says the worker no longer holds the step:
// 409 not_claimant or lease_expired. The worker stops working on the step
// and does not report on it again.
var ErrLost = errors.New("the step's claim was lost")

// APIError is an error reply from the factory server.
type APIError = apiclient.Error

// Client speaks the worker side of the step protocol
// (docs/architecture/workers.md) to a factory server.
type Client struct {
	// URL is the server's base URL, such as http://factory:8080.
	URL string
	// Token returns the bearer token for one request, or "" for none. It is
	// called for every request until the worker registers; with a credential
	// from registration the worker uses that instead.
	Token func() (string, error)
	// HTTP is the client to use; nil means http.DefaultClient.
	HTTP *http.Client
	// Propagator, when set, sends the trace context of each call's ctx in
	// its headers, so the server's spans join the step's trace.
	Propagator propagation.TextMapPropagator
}

// Step is a claimed step, as the claim response carries it.
type Step struct {
	ID         string          `json:"id"`
	Key        string          `json:"key"`
	Kind       string          `json:"kind"`
	Params     json.RawMessage `json:"params"`
	SandboxKey string          `json:"sandbox_key"`
	Attempts   int             `json:"attempts"`
}

// Item is the part of a work item the worker reads.
type Item struct {
	ID          string   `json:"id"`
	Source      string   `json:"source"`
	ExternalURL string   `json:"external_url"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	Repos       []string `json:"repos"`
}

// Output is a pull request or commit, as the claim lists the item's outputs
// and as a result records one.
type Output struct {
	Repo   string `json:"repo"`
	Kind   string `json:"kind"`
	Branch string `json:"branch"`
	URL    string `json:"url"`
	SHA    string `json:"sha"`
	Status string `json:"status"`
}

// Claim is what a claim hands the worker: the step, its item, the results
// of the graph's succeeded steps by key, and the item's outputs.
type Claim struct {
	Step    Step                       `json:"step"`
	Item    Item                       `json:"item"`
	Results map[string]json.RawMessage `json:"results"`
	Outputs []Output                   `json:"outputs"`
	// Trace is the W3C trace context of the step's attempt; the worker's
	// span for the step continues it. Empty when the server does not trace.
	Trace map[string]string `json:"trace"`
}

// Result is how a step ended. Outcome is succeeded, failed or blocked.
type Result struct {
	Outcome   string   `json:"outcome"`
	Result    any      `json:"result"`
	Reason    string   `json:"reason"`
	Retryable bool     `json:"retryable"`
	Outputs   []Output `json:"outputs"`
}

// call sends one JSON request and decodes a 200 reply into out. ok is false
// for a 204. An error reply that means the claim is gone also matches ErrLost.
func (c *Client) call(ctx context.Context, method, path string, in, out any) (ok bool, err error) {
	api := apiclient.Client{URL: c.URL, Token: c.Token, HTTP: c.HTTP}
	ok, err = api.Call(ctx, method, path, c.traceHeader(ctx), in, out)
	if err != nil {
		return false, lost(err)
	}
	return ok, nil
}

// traceHeader carries ctx's trace context, or is nil without a propagator.
func (c *Client) traceHeader(ctx context.Context) http.Header {
	if c.Propagator == nil {
		return nil
	}
	header := http.Header{}
	c.Propagator.Inject(ctx, propagation.HeaderCarrier(header))
	return header
}

// lost wraps an error reply that means the claim is gone in ErrLost.
func lost(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.Code == "not_claimant" || apiErr.Code == "lease_expired") {
		return fmt.Errorf("%w: %w", ErrLost, err)
	}
	return err
}

// Registration is what Register returns: the worker's ID, its API credential
// when workload identity is on, and its model proxy token and path when the
// server proxies model API calls (#81).
type Registration struct {
	ID              string `json:"id"`
	Credential      string `json:"credential"`
	ModelProxyToken string `json:"model_proxy_token"`
	ModelProxyPath  string `json:"model_proxy_path"`
}

// Register registers the worker as a cluster worker named name and returns
// its Registration. The same name gets the same ID back. A server with
// workload identity on also returns the worker's credential, once: the bearer
// token for every later call, in place of the pod's token. When the server
// proxies model API calls, Registration also carries the per-sandbox model
// proxy token and path.
func (c *Client) Register(ctx context.Context, name, version string, harnesses []string) (Registration, error) {
	in := map[string]any{"name": name, "kind": "cluster", "version": version, "capabilities": map[string]any{"harnesses": harnesses}}
	var reg Registration
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/workers", in, &reg); err != nil {
		return Registration{}, fmt.Errorf("register: %w", err)
	}
	return reg, nil
}

// Heartbeat extends the worker's leases and returns the IDs it still holds
// and the lease length.
func (c *Client) Heartbeat(ctx context.Context, workerID string) (held []string, lease time.Duration, err error) {
	var hb struct {
		Held         []string `json:"held"`
		LeaseSeconds float64  `json:"lease_seconds"`
	}
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/workers/"+workerID+"/heartbeat", nil, &hb); err != nil {
		return nil, 0, fmt.Errorf("heartbeat: %w", err)
	}
	return hb.Held, time.Duration(hb.LeaseSeconds * float64(time.Second)), nil
}

// Claim claims the next step, restricted to sandboxKey when it is set. ok
// is false when the server has nothing to hand out.
func (c *Client) Claim(ctx context.Context, workerID, sandboxKey string) (claim Claim, ok bool, err error) {
	var in any
	if sandboxKey != "" {
		in = map[string]string{"sandbox_key": sandboxKey}
	}
	ok, err = c.call(ctx, http.MethodPost, "/api/v1/workers/"+workerID+"/claim", in, &claim)
	if err != nil {
		return Claim{}, false, fmt.Errorf("claim: %w", err)
	}
	return claim, ok, nil
}

// Stage reports progress on a step and records outputs pushed so far.
func (c *Client) Stage(ctx context.Context, stepID, workerID, stage string, outputs []Output) error {
	in := map[string]any{"worker_id": workerID, "stage": stage, "outputs": outputs}
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/steps/"+stepID+"/stage", in, nil); err != nil {
		return fmt.Errorf("report stage %s: %w", stage, err)
	}
	return nil
}

// Report reports a step's result. The claim ends.
func (c *Client) Report(ctx context.Context, stepID, workerID string, r Result) error {
	in := struct {
		WorkerID string `json:"worker_id"`
		Result
	}{workerID, r}
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/steps/"+stepID+"/result", in, nil); err != nil {
		return fmt.Errorf("report the result: %w", err)
	}
	return nil
}

// Release gives a step back untouched: no attempt is counted.
func (c *Client) Release(ctx context.Context, stepID, workerID, reason string) error {
	in := map[string]string{"worker_id": workerID, "reason": reason}
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/steps/"+stepID+"/release", in, nil); err != nil {
		return fmt.Errorf("release: %w", err)
	}
	return nil
}

// CodehostToken asks for a code host token for repo, which the worker's
// claim on item itemID must cover.
func (c *Client) CodehostToken(ctx context.Context, itemID, workerID, repo string) (codehost.Token, error) {
	var token codehost.Token
	in := map[string]string{"worker_id": workerID, "repo": repo}
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/work/"+itemID+"/codehost-token", in, &token); err != nil {
		return codehost.Token{}, fmt.Errorf("get a code host token for %s: %w", repo, err)
	}
	return token, nil
}

// UploadOutput keeps a gate run's combined output with the step, replacing
// an earlier run's. The server takes at most 5 MiB.
func (c *Client) UploadOutput(ctx context.Context, stepID, workerID string, output []byte) error {
	api := apiclient.Client{URL: c.URL, Token: c.Token, HTTP: c.HTTP}
	path := "/api/v1/steps/" + stepID + "/output?worker_id=" + url.QueryEscape(workerID)
	if _, err := api.Send(ctx, http.MethodPut, path, c.traceHeader(ctx), "text/plain; charset=utf-8", output, nil); err != nil {
		return fmt.Errorf("upload the gate output: %w", lost(err))
	}
	return nil
}

// PreviewReport is what a worker sends to POST /api/v1/steps/{id}/preview while
// starting or serving a preview step.
type PreviewReport struct {
	WorkerID  string `json:"worker_id"`
	Port      int    `json:"port"`
	Branch    string `json:"branch,omitempty"`
	CommitSHA string `json:"commit_sha,omitempty"`
	State     string `json:"state"`
	TTL       string `json:"ttl,omitempty"`
}

// ReportPreview reports that a running preview step is starting or ready.
func (c *Client) ReportPreview(ctx context.Context, stepID string, req PreviewReport) error {
	if _, err := c.call(ctx, http.MethodPost, "/api/v1/steps/"+stepID+"/preview", req, nil); err != nil {
		return fmt.Errorf("report preview %s: %w", req.State, err)
	}
	return nil
}
