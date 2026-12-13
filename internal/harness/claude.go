package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"

	"github.com/autobutler-org/factory/internal/sessionexec"
)

// ClaudeCode drives the claude CLI, locally or through Runner (in a separate
// session container). Run passes --output-format stream-json --verbose, so
// Request.Output gets one JSON event per line as the session works rather than
// only the final result.
type ClaudeCode struct {
	// Bin is the claude executable. Empty means "claude" on PATH.
	Bin string
	// Args are the session flags. Nil means "--permission-mode
	// bypassPermissions": the session edits files and runs any command
	// without asking, because headless there is nobody to ask and every
	// other mode refuses commands outside a read-only allowlist. It is
	// meant for a sandbox (the worker's pod), which is the boundary. Claude
	// Code refuses the mode as root; the session container runs as uid 1001.
	Args []string
	// Runner executes the CLI. Nil uses sessionexec.Local.
	Runner sessionexec.Runner
}

// Name implements [Harness].
func (*ClaudeCode) Name() string { return "claude-code" }

func (c *ClaudeCode) binName() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "claude"
}

func (c *ClaudeCode) runner() sessionexec.Runner {
	if c.Runner != nil {
		return c.Runner
	}
	return sessionexec.Local{}
}

// Check implements [Harness].
func (c *ClaudeCode) Check(ctx context.Context) error {
	name := c.binName()
	// A logged-out CLI exits non-zero but still prints the JSON, so the exit
	// status is ignored in favor of the output.
	var out bytes.Buffer
	runErr := c.runner().Run(ctx, sessionexec.Spec{
		Argv:    []string{name, "auth", "status", "--json"},
		EnvMode: sessionexec.EnvHarness,
		Stdout:  &out,
		Stderr:  io.Discard,
	})
	if errors.Is(runErr, exec.ErrNotFound) {
		return fmt.Errorf("%w: %q was not found; install Claude Code (https://claude.com/claude-code) and make sure it is on PATH", ErrNotInstalled, name)
	}
	var status struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if err := json.Unmarshal(out.Bytes(), &status); err != nil {
		return fmt.Errorf("could not read the output of `%s auth status --json` (%w); run it by hand to see what is wrong, and upgrade Claude Code if the command is unknown", name, errors.Join(runErr, err))
	}
	if !status.LoggedIn {
		return fmt.Errorf("%w: run `%s auth login` on this machine, then try again", ErrNotLoggedIn, name)
	}
	return nil
}

// Run implements [Harness].
func (c *ClaudeCode) Run(ctx context.Context, req Request) error {
	name := c.binName()
	args := c.Args
	if args == nil {
		args = []string{"--permission-mode", "bypassPermissions"}
	}
	// The tail is kept to tell a usage limit from any other failure.
	tail := &tailWriter{}
	output := io.Writer(tail)
	if req.Output != nil {
		output = io.MultiWriter(req.Output, tail)
	}
	// The prompt goes in on stdin so it is never parsed as a flag. stream-json
	// (which needs --verbose with --print) writes each event as a JSON line as
	// it happens, so the output shows where a session stopped; plain --print
	// writes only the final result.
	argv := append([]string{name, "--print", "--output-format", "stream-json", "--verbose"}, args...)
	err := c.runner().Run(ctx, sessionexec.Spec{
		Argv:     argv,
		Dir:      req.Dir,
		Env:      req.Env,
		EnvMode:  sessionexec.EnvHarness,
		ExtraEnv: req.ExtraEnv,
		Stdin:    []byte(req.Prompt),
		Stdout:   output,
		Stderr:   output,
	})
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("%w: %q was not found; install Claude Code (https://claude.com/claude-code) and make sure it is on PATH", ErrNotInstalled, name)
	case ctx.Err() != nil:
		return fmt.Errorf("claude session canceled: %w", ctx.Err())
	case errors.Is(err, exec.ErrWaitDelay):
		return nil // claude itself exited 0; only a leftover child lingered
	case err != nil:
		return failure(c.Name(), "claude", err, tail)
	}
	return nil
}
