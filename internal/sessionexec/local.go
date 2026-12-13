package sessionexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// Local runs commands as direct child processes in their own process session
// and group. It is used when no session container socket is configured (local
// development and unit tests).
type Local struct{}

var _ Runner = Local{}

// Run implements Runner.
func (Local) Run(ctx context.Context, spec Spec) error {
	if len(spec.Argv) == 0 {
		return errors.New("sessionexec: empty command")
	}
	bin, err := exec.LookPath(spec.Argv[0])
	if err != nil {
		return fmt.Errorf("%w: %w", exec.ErrNotFound, err)
	}
	env, cleanup, err := resolveEnv(spec)
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}

	cmd := exec.CommandContext(ctx, bin, spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = env
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	// Lead a new session and process group so the child is detached from any
	// controlling terminal and its entire subtree can be killed together.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	killGroup := func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.Cancel = killGroup
	cmd.WaitDelay = waitDelay

	if err := cmd.Start(); err != nil {
		return err
	}
	err = cmd.Wait()
	_ = killGroup()
	if err == nil {
		return nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return exec.ErrWaitDelay
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &ExitError{Code: exitErr.ExitCode()}
	}
	return err
}

func resolveEnv(spec Spec) (env []string, cleanup func(), err error) {
	if spec.Env != nil {
		env = spec.Env
		switch spec.EnvMode {
		case EnvHarness:
			if len(spec.ExtraEnv) > 0 {
				env = WithEnv(env, spec.ExtraEnv...)
			}
		case EnvPreview:
			if allowed := filterPreviewExtra(spec.ExtraEnv); len(allowed) > 0 {
				env = WithEnv(env, allowed...)
			}
		}
		return env, nil, nil
	}
	switch spec.EnvMode {
	case "":
		return nil, nil, nil
	case EnvHarness:
		env = HarnessEnv(os.Environ())
		if len(spec.ExtraEnv) > 0 {
			env = WithEnv(env, spec.ExtraEnv...)
		}
		return env, nil, nil
	case EnvGate:
		scratch, err := os.MkdirTemp("", "factory-gate-")
		if err != nil {
			return nil, nil, fmt.Errorf("create gate scratch directory: %w", err)
		}
		return GateEnv(os.Environ(), scratch), func() { _ = RemoveTree(scratch) }, nil
	case EnvPreview:
		scratch, err := os.MkdirTemp("", "factory-preview-")
		if err != nil {
			return nil, nil, fmt.Errorf("create preview scratch directory: %w", err)
		}
		return PreviewEnv(os.Environ(), scratch, spec.ExtraEnv), func() { _ = RemoveTree(scratch) }, nil
	default:
		return nil, nil, fmt.Errorf("sessionexec: unknown env mode %q", spec.EnvMode)
	}
}
