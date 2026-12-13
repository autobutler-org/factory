// Package sessionexec runs agent sessions, repository gate commands, and live
// preview servers, either locally as child processes or in a separate session
// container over a Unix domain socket. It builds scrubbed session, gate, and
// preview environments, streams stdout and stderr, enforces process-group
// teardown on exit or cancellation, and normalizes group permissions on the
// shared workspace so the worker uid can read and remove files written by the
// session uid.
//
// The package does not know about HTTP, CLI flags, or SQL.
package sessionexec

import (
	"context"
	"fmt"
	"io"
	"time"
)

const (
	// EnvHarness selects the agent session environment: base variables plus
	// harness settings (ANTHROPIC_*, CLAUDE_*, XAI_*) and Spec.ExtraEnv.
	EnvHarness = "harness"
	// EnvGate selects the repository gate environment: base variables only,
	// with HOME and TMPDIR pointed at a fresh scratch directory. Spec.ExtraEnv
	// is never applied.
	EnvGate = "gate"
	// EnvPreview selects the preview server environment: the scrubbed gate
	// environment plus only the allowlisted preview variables (PORT and HOST)
	// from Spec.ExtraEnv.
	EnvPreview = "preview"

	// DefaultSocketPath is where the session container listens inside a worker pod.
	DefaultSocketPath = "/run/factory-session/exec.sock"

	// waitDelay bounds how long Wait waits for lingering children holding
	// stdout or stderr open after the main process exits.
	waitDelay = 5 * time.Second
)

// Spec describes one command to execute.
type Spec struct {
	// Argv is the command and its arguments. Argv[0] is resolved on PATH.
	Argv []string
	// Dir is the working directory. Empty keeps the runner's working directory.
	Dir string
	// Env, when non-nil, is the full environment for Local runs. Remote runs
	// always build the environment on the server from EnvMode.
	Env []string
	// EnvMode selects EnvHarness, EnvGate, or EnvPreview when Env is nil (and
	// always on remote runs).
	EnvMode string
	// ExtraEnv layers KEY=VALUE overrides on top of EnvHarness, or only
	// allowlisted preview keys (PORT, HOST) on top of EnvPreview; it is ignored
	// for EnvGate.
	ExtraEnv []string
	// Stdin is delivered as the command's standard input when non-empty.
	Stdin []byte
	// Stdout and Stderr receive streamed output sequentially. Nil discards.
	Stdout io.Writer
	Stderr io.Writer
}

// Runner executes commands described by Spec.
type Runner interface {
	Run(ctx context.Context, spec Spec) error
}

// ExitError reports a command that exited with a non-zero status code.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.Code)
}
