package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

// WorkPage is one page of GET /api/v1/work.
type WorkPage struct {
	Items      []db.WorkItem `json:"items"`
	NextCursor string        `json:"next_cursor"`
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	_, err := c.Call(ctx, http.MethodGet, path, nil, nil, out)
	return err
}

// ListWork lists work items. filter holds the query parameters the route
// takes: state, source, repo, claimed_by, limit and cursor.
func (c *Client) ListWork(ctx context.Context, filter url.Values) (WorkPage, error) {
	var page WorkPage
	path := "/api/v1/work"
	if len(filter) > 0 {
		path += "?" + filter.Encode()
	}
	err := c.get(ctx, path, &page)
	return page, err
}

// Work returns one work item.
func (c *Client) Work(ctx context.Context, id string) (db.WorkItem, error) {
	var item db.WorkItem
	err := c.get(ctx, "/api/v1/work/"+url.PathEscape(id), &item)
	return item, err
}

// Events returns an item's events, oldest first.
func (c *Client) Events(ctx context.Context, id string) ([]db.WorkEvent, error) {
	var out struct {
		Events []db.WorkEvent `json:"events"`
	}
	err := c.get(ctx, "/api/v1/work/"+url.PathEscape(id)+"/events", &out)
	return out.Events, err
}

// Graph returns an item's latest step graph, or nil before it is planned.
func (c *Client) Graph(ctx context.Context, id string) (*work.GraphView, error) {
	var g work.GraphView
	err := c.get(ctx, "/api/v1/work/"+url.PathEscape(id)+"/graph", &g)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// Workers lists the worker registry by name.
func (c *Client) Workers(ctx context.Context) ([]work.WorkerView, error) {
	var out struct {
		Workers []work.WorkerView `json:"workers"`
	}
	err := c.get(ctx, "/api/v1/workers", &out)
	return out.Workers, err
}

// Status returns the factory at a glance.
func (c *Client) Status(ctx context.Context) (work.Status, error) {
	var st work.Status
	err := c.get(ctx, "/api/v1/status", &st)
	return st, err
}

// Enqueued is the reply to an enqueue.
type Enqueued struct {
	Item    db.WorkItem `json:"item"`
	Created bool        `json:"created"`
	Changed bool        `json:"changed"`
	Reason  string      `json:"reason"`
}

// BatchResult is one item's result in a batch enqueue: Status is the one a
// single enqueue of it would have answered, and Error is set when it was
// not enqueued.
type BatchResult struct {
	Index   int          `json:"index"`
	Status  int          `json:"status"`
	Item    *db.WorkItem `json:"item,omitempty"`
	Created bool         `json:"created"`
	Changed bool         `json:"changed"`
	Reason  string       `json:"reason,omitempty"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// EnqueueBatch enqueues up to api.MaxBatch items by value, each the body POST
// /api/v1/work takes, and returns a result per item, in order.
// idempotencyKey, when set, makes a repeat of the batch return the first
// items.
func (c *Client) EnqueueBatch(ctx context.Context, items []json.RawMessage, idempotencyKey string) ([]BatchResult, error) {
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {idempotencyKey}}
	}
	var out struct {
		Results []BatchResult `json:"results"`
	}
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work:batch", header, map[string]any{"items": items}, &out)
	return out.Results, err
}

// Enqueue enqueues work by value: item is the body POST /api/v1/work takes.
// idempotencyKey, when set, makes a repeat return the first item.
func (c *Client) Enqueue(ctx context.Context, item any, idempotencyKey string) (Enqueued, error) {
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {idempotencyKey}}
	}
	var out Enqueued
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work", header, item, &out)
	return out, err
}

// Transition asks to move an item to state to. A refusal is an *Error;
// illegal_transition carries the states it may move to.
func (c *Client) Transition(ctx context.Context, id, to, reason string) (db.WorkItem, error) {
	var item db.WorkItem
	in := map[string]string{"to": to, "reason": reason}
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work/"+url.PathEscape(id)+"/transitions", nil, in, &item)
	return item, err
}

// ClaimLocal claims a ready item for the caller's own machine: a local
// claim held by the caller's local worker.
func (c *Client) ClaimLocal(ctx context.Context, id string) (db.WorkItem, error) {
	return c.itemCall(ctx, id, "claim", nil)
}

// ReleaseLocal gives back an item the caller holds under a local claim.
func (c *Client) ReleaseLocal(ctx context.Context, id, reason string) (db.WorkItem, error) {
	return c.itemCall(ctx, id, "release", map[string]string{"reason": reason})
}

// Steal takes an in_progress item from whoever works it, as the caller's
// local claim.
func (c *Client) Steal(ctx context.Context, id string) (db.WorkItem, error) {
	return c.itemCall(ctx, id, "steal", nil)
}

func (c *Client) itemCall(ctx context.Context, id, action string, in any) (db.WorkItem, error) {
	var item db.WorkItem
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work/"+url.PathEscape(id)+"/"+action, nil, in, &item)
	return item, err
}

// Sandbox is one of an item's worker sandboxes, as GET
// /api/v1/work/{id}/sandboxes lists it.
type Sandbox struct {
	Name    string        `json:"name"`
	Key     string        `json:"key"`
	Repo    string        `json:"repo"`
	Image   string        `json:"image"`
	Phase   sandbox.Phase `json:"phase"`
	Created time.Time     `json:"created"`
}

// Sandboxes lists an item's sandboxes that still exist, oldest first.
func (c *Client) Sandboxes(ctx context.Context, id string) ([]Sandbox, error) {
	var out struct {
		Sandboxes []Sandbox `json:"sandboxes"`
	}
	err := c.get(ctx, "/api/v1/work/"+url.PathEscape(id)+"/sandboxes", &out)
	return out.Sandboxes, err
}

// SandboxLog is one read of a sandbox's worker log.
type SandboxLog struct {
	Lines  []sandbox.LogLine `json:"lines"`
	Cursor string            `json:"cursor"`
	More   bool              `json:"more"`
	// Pending says why the worker container has not started, when it has not.
	Pending *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"pending"`
}

// SandboxLogs reads a sandbox's log: the last lines, or with after (a
// cursor from an earlier read) the lines since.
func (c *Client) SandboxLogs(ctx context.Context, id, name, after string) (SandboxLog, error) {
	path := "/api/v1/work/" + url.PathEscape(id) + "/sandboxes/" + url.PathEscape(name) + "/logs"
	if after != "" {
		path += "?after=" + url.QueryEscape(after)
	}
	var out SandboxLog
	err := c.get(ctx, path, &out)
	return out, err
}

// Previews lists an item's live previews, newest first.
func (c *Client) Previews(ctx context.Context, id string) ([]work.Preview, error) {
	var out struct {
		Previews []work.Preview `json:"previews"`
	}
	err := c.get(ctx, "/api/v1/work/"+url.PathEscape(id)+"/previews", &out)
	return out.Previews, err
}

// StartPreview requests a fresh preview for id (optionally scoped to repo) and
// returns the reset preview step.
func (c *Client) StartPreview(ctx context.Context, id, repo string) (db.WorkStep, error) {
	var in any
	if repo != "" {
		in = map[string]string{"repo": repo}
	}
	var out struct {
		Step db.WorkStep `json:"step"`
	}
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work/"+url.PathEscape(id)+"/previews/start", nil, in, &out)
	return out.Step, err
}

// StopPreview stops active previews for id (or only repo when repo is set) and
// returns the previews that were stopped.
func (c *Client) StopPreview(ctx context.Context, id, repo, reason string) ([]work.Preview, error) {
	in := map[string]string{}
	if repo != "" {
		in["repo"] = repo
	}
	if reason != "" {
		in["reason"] = reason
	}
	var body any
	if len(in) > 0 {
		body = in
	}
	var out struct {
		Stopped []work.Preview `json:"stopped"`
	}
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/work/"+url.PathEscape(id)+"/previews/stop", nil, body, &out)
	return out.Stopped, err
}
