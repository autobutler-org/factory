package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/autobutler-org/factory/internal/sessionexec"
)

// Grok drives the grok CLI, locally or through Runner (in a separate session
// container).
type Grok struct {
	// Bin is the grok executable. Empty means "grok" on PATH.
	Bin string
	// Args are the session flags. Nil means "--permission-mode acceptEdits",
	// which lets the session edit files in its working directory and nothing
	// more. A worker that wants the session to run commands sets its own.
	Args []string
	// Runner executes the CLI. Nil uses sessionexec.Local.
	Runner sessionexec.Runner
}

// Name implements [Harness].
func (*Grok) Name() string { return "grok" }

func (g *Grok) binName() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "grok"
}

func (g *Grok) runner() sessionexec.Runner {
	if g.Runner != nil {
		return g.Runner
	}
	return sessionexec.Local{}
}

// grokModelsAuth reads the first line of `grok models`. grok 1.0.52 prints
// that line and exits 0 both when it is logged in ("You are logged in
// with ...", "You are using XAI_API_KEY.", "You are authenticated via ...")
// and when it is not ("You are not authenticated."), so the exit status is
// not the login.
func grokModelsAuth(out string) (loggedIn, recognized bool) {
	var line string
	for _, candidate := range strings.Split(out, "\n") {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" {
			line = candidate
			break
		}
	}
	switch {
	case strings.HasPrefix(line, "You are not authenticated"):
		return false, true
	case strings.HasPrefix(line, "You are logged in"),
		strings.HasPrefix(line, "You are using XAI_API_KEY"),
		strings.HasPrefix(line, "You are authenticated via"):
		return true, true
	default:
		return false, false
	}
}

// Check implements [Harness].
func (g *Grok) Check(ctx context.Context) error {
	name := g.binName()
	// models prints the login and returns without starting a session.
	// A logged-out CLI still exits 0, so the exit status is ignored in
	// favor of the output.
	var out bytes.Buffer
	runErr := g.runner().Run(ctx, sessionexec.Spec{
		Argv:    []string{name, "models"},
		EnvMode: sessionexec.EnvHarness,
		Stdout:  &out,
		Stderr:  io.Discard,
	})
	if errors.Is(runErr, exec.ErrNotFound) {
		return fmt.Errorf("%w: %q was not found; install the Grok CLI (https://x.ai/cli/install.sh) and make sure it is on PATH", ErrNotInstalled, name)
	}
	loggedIn, recognized := grokModelsAuth(out.String())
	switch {
	case !recognized:
		return fmt.Errorf("could not read the output of `%s models` (%w); run it by hand to see what is wrong, and upgrade the Grok CLI if the command is unknown", name, errors.Join(runErr, errors.New("unrecognized login status")))
	case !loggedIn:
		return fmt.Errorf("%w: run `%s login` on this machine, then try again", ErrNotLoggedIn, name)
	default:
		return nil
	}
}

// Run implements [Harness].
func (g *Grok) Run(ctx context.Context, req Request) error {
	name := g.binName()
	args := g.Args
	if args == nil {
		args = []string{"--permission-mode", "acceptEdits"}
	}
	// The tail is kept to tell a usage limit from any other failure.
	tail := &tailWriter{}
	output := io.Writer(tail)
	if req.Output != nil {
		output = io.MultiWriter(req.Output, tail)
	}
	// -p - is grok 1.0.52's headless single-turn mode. The "-" reads the
	// prompt from stdin ("pipe the prompt into grok") and the result is
	// written to stdout. The default output format is plain text, so a
	// caller is not required to parse it. Headless mode starts a fresh session
	// unless --resume or --continue is set, and neither is set here.
	// The prompt goes in on stdin so it is never parsed as a flag.
	argv := append([]string{name, "-p", "-"}, args...)
	err := g.runner().Run(ctx, sessionexec.Spec{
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
		return fmt.Errorf("%w: %q was not found; install the Grok CLI (https://x.ai/cli/install.sh) and make sure it is on PATH", ErrNotInstalled, name)
	case ctx.Err() != nil:
		return fmt.Errorf("grok session canceled: %w", ctx.Err())
	case errors.Is(err, exec.ErrWaitDelay):
		return nil // grok itself exited 0; only a leftover child lingered
	case err != nil:
		return failure(g.Name(), "grok", err, tail)
	}
	return nil
}
