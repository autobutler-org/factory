// Package worker is the step executor that runs inside a worker sandbox: it
// registers with the factory server, heartbeats, claims one step at a time,
// runs the code for the step's kind, and reports the result, until the
// server has nothing more to hand it. See docs/architecture/worker.md.
//
// A fresh sandbox can have no network for its first seconds, so a call that
// never reached its host (registration, and git against the code host) is
// retried with backoff for a bounded time, then fails with
// ErrNetworkNotReady; a step that fails that way is retryable.
//
// Each sandbox step kind (workspace, implement, gate, secret_scan, open_pr,
// preview, review, fix) and merge is ported from schmeide's runner, re-pointed at the
// step protocol. Every kind is safe to run twice and rebuilds what it needs
// from the claim (the results of earlier steps and the item's outputs) and
// the pushed branch, so a step can land in a fresh sandbox with an empty
// disk. Each gate run's output, cut to 5 MiB, is uploaded to the server so it
// outlives the sandbox, and a failed gate's reason quotes the lines that look
// like failures; a fix whose gate fails hands that output to one more
// session. A fix session may rewrite the pull request text, and the worker
// updates the open pull request's title and body from it.
// A gate round that fails while a fix round is left reports the
// verdict fail, and the fix-gate step after it hands that failure to a
// session. A session asked to make a gate pass may change the files that
// define the gate; the worker names them in the step's result, flags them in
// the pull request body, and tells the review sessions.
//
// In Kubernetes sandboxes (#82), sessions and the gate run in a separate
// sidecar container (uid 1001) over Config.SessionSocket, with a separate PID
// namespace, no access to the worker's token volume or private bare clones
// (Config.CloneDir), and a shared workspace volume. As defense in depth, the
// worker also makes itself non-dumpable and verifies that at startup; in
// legacy single-container --contained mode it kills every other process before
// git gets a code host token (the session boundary in
// docs/architecture/worker.md).
//
// Each step is a span named by its kind, continuing the trace context the
// claim hands over, with an event per stage report (Config.Tracer); the
// step's log lines carry work_item_id and, when traced, trace_id.
//
// The package does not decide what runs next (the server's graph does),
// does not plan, and does not start sandboxes. cmd/factory parses the flags
// and calls Run.
package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/harness"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/sessionexec"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	// releaseTimeout bounds the release of a step on shutdown.
	releaseTimeout = 10 * time.Second
	// checkTimeout bounds the startup check that a child cannot read the
	// worker.
	checkTimeout = 10 * time.Second
)

// errLost is the cancel cause of a step the heartbeat no longer lists.
var errLost = errors.New("the heartbeat no longer lists the step")

// Config is what a worker needs.
type Config struct {
	// Client talks to the factory server.
	Client *Client
	// Name is the worker's name; the server gives the same name the same ID.
	Name string
	// Version is reported when the worker registers.
	Version string
	// SandboxKey, when set, restricts claims to that chain's steps.
	SandboxKey string
	// WorkDir holds one shared working-tree checkout per sandbox key.
	WorkDir string
	// CloneDir holds one worker-private bare clone per sandbox key. When empty,
	// bare clones live alongside working trees under WorkDir.
	CloneDir string
	// SessionSocket is the Unix domain socket of the session container's
	// session-agent (#82). When set, agent sessions and the gate run over it
	// instead of as children of the worker.
	SessionSocket string
	// Runner executes gate commands (and identifies remote session mode). When
	// nil and SessionSocket is set, Run constructs sessionexec.NewClient.
	Runner sessionexec.Runner
	// Harnesses run agent sessions, in order of preference.
	Harnesses []harness.Harness
	// GitURL is the base of a repository's clone URL:
	// <GitURL>/<owner>/<name>.git.
	GitURL string
	// Host returns the code host for repo, asking tokens for its token.
	Host func(repo string, tokens func(context.Context) (string, error)) codehost.Host
	// IdleLimit kills a session silent this long. Zero is DefaultIdleLimit.
	IdleLimit time.Duration
	// Output receives session output. Nil discards it.
	Output io.Writer
	// Log is the worker's logger. Nil discards.
	Log *slog.Logger
	// Tracer records a span per step, under the trace context the claim
	// hands over, with an event per stage report. Nil records none. Set
	// Client.Propagator too, so the server's spans for the step's calls join
	// the trace.
	Tracer trace.Tracer
	// Contained says the worker has a container of its own (a sandbox Job):
	// Run then refuses to start unless a child cannot read its memory, and
	// kills every other process in the container before any git command
	// that carries a code host token. Never set it on a shared machine:
	// that kill reaches every process of the user.
	Contained bool
	// ModelProxy requires the server to return a per-sandbox model proxy token
	// at registration and injects it (with ANTHROPIC_BASE_URL) into agent
	// session environments from worker memory only.
	ModelProxy bool
	// netWait is how long a call that cannot reach its host is retried
	// while the sandbox's network comes up; zero is the default. Tests
	// shorten it.
	netWait netWait
	// previewReadyTimeout and previewPollInterval override the default preview
	// startup timeout (5m) and readiness poll interval (250ms) in tests.
	previewReadyTimeout time.Duration
	previewPollInterval time.Duration
}

// current is the step being worked on, shared with the heartbeat.
type current struct {
	mu     sync.Mutex
	id     string
	cancel context.CancelCauseFunc
}

func (c *current) set(id string, cancel context.CancelCauseFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id, c.cancel = id, cancel
}

// drop cancels the current step when held does not list it.
func (c *current) drop(held []string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id == "" || slices.Contains(held, c.id) {
		return "", false
	}
	c.cancel(errLost)
	return c.id, true
}

// Run registers, then claims and runs steps until the server has none left
// for this worker, and returns nil. When ctx ends (SIGTERM), the step in hand
// is released, which counts no attempt, and Run returns nil. A step whose
// claim is lost is abandoned without a report.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Tracer == nil {
		cfg.Tracer = noop.NewTracerProvider().Tracer("")
	}
	if cfg.IdleLimit <= 0 {
		cfg.IdleLimit = DefaultIdleLimit
	}
	if len(cfg.Harnesses) == 0 {
		return errors.New("no agent harness is configured; install claude or grok, or pass --harnesses")
	}
	// Before anything else runs: no session may read the worker's memory,
	// where its credential and code host tokens live (#48).
	if err := protect(); err != nil {
		return err
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return fmt.Errorf("git was not found on PATH (%w); install git", err)
	}
	if gitBin, err = filepath.Abs(gitBin); err != nil {
		return fmt.Errorf("resolve git: %w", err)
	}
	var sweepFn func(context.Context) error
	if cfg.Contained || cfg.SessionSocket != "" {
		checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
		err := checkProtected(checkCtx)
		cancel()
		if err == nil {
			err = checkGit(gitBin)
		}
		if err != nil {
			return fmt.Errorf("the session boundary does not hold, so no session is started: %w. "+
				"Run the worker on a runtime that honors non-dumpable processes (docs/architecture/worker.md)", err)
		}
	}
	if cfg.Contained && cfg.SessionSocket == "" {
		sweepFn = sweep
	}
	if cfg.Runner == nil && cfg.SessionSocket != "" {
		cfg.Runner = sessionexec.NewClient(cfg.SessionSocket)
	}
	names := make([]string, len(cfg.Harnesses))
	for i, h := range cfg.Harnesses {
		names[i] = h.Name()
	}
	// Registering is the worker's first network call. A fresh pod can have
	// no DNS for its first seconds, so a call that got no reply is retried
	// for a while (#76).
	var reg Registration
	err = cfg.netWait.do(ctx, cfg.Log, "registering with the factory server", unreachable, func() error {
		var err error
		reg, err = cfg.Client.Register(ctx, cfg.Name, cfg.Version, names)
		return err
	})
	if err != nil {
		return err
	}
	if cfg.ModelProxy && reg.ModelProxyToken == "" {
		return errors.New("server did not return a model proxy token: set ANTHROPIC_API_KEY on factory serve, or unset --model-proxy")
	}
	id := reg.ID
	if reg.Credential != "" {
		// From here on the worker is its credential, held only in memory; the
		// pod's token is spent.
		client := *cfg.Client
		client.Token = func() (string, error) { return reg.Credential, nil }
		cfg.Client = &client
	}
	var modelProxyURL, modelProxyToken string
	if reg.ModelProxyToken != "" {
		proxyPath := cmp.Or(reg.ModelProxyPath, "/proxy/anthropic")
		modelProxyURL = strings.TrimSuffix(cfg.Client.URL, "/") + proxyPath
		modelProxyToken = reg.ModelProxyToken
	}
	_, lease, err := cfg.Client.Heartbeat(ctx, id)
	if err != nil {
		return err
	}
	log := cfg.Log.With("worker_id", id)
	log.Info("registered", "name", cfg.Name, "sandbox_key", cfg.SandboxKey, "lease", lease)

	cur := &current{}
	beatCtx, stopBeat := context.WithCancel(ctx)
	defer stopBeat()
	go heartbeat(beatCtx, cfg.Client, id, max(lease/3, time.Second), cur, log)

	e := &executor{
		cfg: cfg, workerID: id, exhausted: map[string]bool{}, git: gitBin, sweep: sweepFn,
		modelProxyURL: modelProxyURL, modelProxyToken: modelProxyToken,
	}
	for {
		claim, ok, err := cfg.Client.Claim(ctx, id, cfg.SandboxKey)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return err
		case !ok:
			log.Info("nothing left to claim; exiting")
			return nil
		}
		spanCtx, span := cfg.Tracer.Start(
			propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier(claim.Trace)), claim.Step.Kind,
			trace.WithAttributes(attribute.String("factory.work_item.id", claim.Item.ID), attribute.String("factory.step.key", claim.Step.Key),
				attribute.String("factory.worker.id", id)))
		sl := log.With("work_item_id", claim.Item.ID, "step_id", claim.Step.ID, "key", claim.Step.Key, "kind", claim.Step.Kind)
		if sc := span.SpanContext(); sc.IsValid() {
			sl = sl.With("trace_id", sc.TraceID().String())
		}
		sl.Info("claimed")
		stepCtx, cancel := context.WithCancelCause(spanCtx)
		cur.set(claim.Step.ID, cancel)
		out := e.run(stepCtx, claim)
		cause := context.Cause(stepCtx)
		cur.set("", nil)
		cancel(nil)
		switch {
		case errors.Is(cause, errLost):
			span.SetStatus(codes.Error, "lost the claim")
			span.End()
			sl.Warn("lost the step's claim; not reporting on it")
			if claim.Step.Kind == plan.Preview {
				return nil
			}
			continue
		case ctx.Err() != nil:
			span.SetStatus(codes.Error, "released on shutdown")
			span.End()
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
			err := cfg.Client.Release(rctx, claim.Step.ID, id, "worker shutting down")
			rcancel()
			switch {
			case err == nil:
				sl.Info("released the step on shutdown")
			case errors.Is(err, ErrLost):
				sl.Info("step claim already ended before shutdown release")
			default:
				sl.Error("could not release the step on shutdown; it returns when its lease expires", "err", err)
			}
			return nil
		}
		r := out.report()
		sl.Info("step finished", "outcome", r.Outcome, "reason", r.Reason, "retryable", r.Retryable)
		span.SetAttributes(attribute.String("factory.step.outcome", r.Outcome))
		if r.Outcome != "succeeded" {
			span.SetStatus(codes.Error, r.Reason)
		}
		reportErr := cfg.Client.Report(spanCtx, claim.Step.ID, id, r)
		span.End()
		if reportErr != nil {
			if errors.Is(reportErr, ErrLost) {
				sl.Warn("the claim ended before the result was reported", "err", reportErr)
				continue
			}
			return reportErr
		}
	}
}

// heartbeat extends the worker's leases every interval and cancels the
// current step when the server no longer lists it.
func heartbeat(ctx context.Context, c *Client, id string, interval time.Duration, cur *current, log *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		held, _, err := c.Heartbeat(ctx, id)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("heartbeat failed", "err", err)
			}
			continue
		}
		if step, dropped := cur.drop(held); dropped {
			log.Warn("the heartbeat no longer lists the step; stopping it", "step_id", step)
		}
	}
}

// outcome is how one run of a step ended.
type outcome struct {
	result  any
	outputs []Output
	// err is a failure; retryable says whether a later attempt could pass.
	err       error
	retryable bool
	// blocked, when set, is the decision the step needs.
	blocked string
}

func succeeded(result any, outputs ...Output) outcome {
	return outcome{result: result, outputs: outputs}
}

// retry is a failure a later attempt may not repeat.
func retry(err error) outcome { return outcome{err: err, retryable: true} }

// final is a failure a later attempt would repeat.
func final(err error) outcome { return outcome{err: err} }

func (o outcome) report() Result {
	switch {
	case o.blocked != "":
		return Result{Outcome: "blocked", Reason: o.blocked, Outputs: o.outputs}
	case o.err != nil:
		return Result{Outcome: "failed", Reason: o.err.Error(), Retryable: o.retryable, Outputs: o.outputs}
	}
	return Result{Outcome: "succeeded", Result: o.result, Outputs: o.outputs}
}

// executor runs steps for one registered worker.
type executor struct {
	cfg      Config
	workerID string
	// git is the absolute path of the git binary, resolved before any
	// session ran, so a git a session puts on PATH is never run.
	git string
	// sweep kills every other process in the sandbox; nil when the worker
	// is not contained.
	sweep func(context.Context) error
	// exhausted are the harnesses that hit their usage limit, by name.
	exhausted map[string]bool
	// modelProxyURL and modelProxyToken are kept only in memory and passed to
	// agent sessions, never to the gate or process environment (#81).
	modelProxyURL   string
	modelProxyToken string
}

// stage reports progress on the step; a failure is logged, not fatal.
func (e *executor) stage(ctx context.Context, claim Claim, stage string, outputs ...Output) {
	trace.SpanFromContext(ctx).AddEvent("stage", trace.WithAttributes(attribute.String("factory.stage", stage)))
	if err := e.cfg.Client.Stage(ctx, claim.Step.ID, e.workerID, stage, outputs); err != nil {
		e.cfg.Log.Warn("could not report the stage", "step_id", claim.Step.ID, "stage", stage, "err", err)
	}
}

// tokens is the code host token source for repo on the claim's item.
func (e *executor) tokens(claim Claim, repo string) *codehost.RefreshingToken {
	return &codehost.RefreshingToken{Fetch: func(ctx context.Context) (codehost.Token, error) {
		return e.cfg.Client.CodehostToken(ctx, claim.Item.ID, e.workerID, repo)
	}}
}

// run runs one claimed step by kind.
func (e *executor) run(ctx context.Context, claim Claim) outcome {
	s, err := newStepRun(e, claim)
	if err != nil {
		return final(err)
	}
	switch claim.Step.Kind {
	case "workspace":
		return s.workspace(ctx)
	case "implement":
		return s.implement(ctx)
	case "gate":
		return s.gate(ctx)
	case "secret_scan":
		return s.secretScan(ctx)
	case "open_pr":
		return s.openPR(ctx)
	case plan.Preview:
		return s.preview(ctx)
	case "review":
		return s.review(ctx)
	case "fix":
		if failure := s.gateFailure(); failure != "" {
			return s.fixGate(ctx, failure)
		}
		return s.fix(ctx)
	case "merge":
		return s.merge(ctx)
	}
	return final(fmt.Errorf("this worker cannot run a %q step", claim.Step.Kind))
}
