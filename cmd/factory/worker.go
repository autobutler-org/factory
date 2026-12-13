package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/harness"
	"github.com/autobutler-org/factory/internal/sessionexec"
	"github.com/autobutler-org/factory/internal/telemetry"
	"github.com/autobutler-org/factory/internal/worker"
)

func workerCommand() command {
	return command{
		name:    "worker",
		summary: "Run the step executor in a worker sandbox.",
		about: `Run the step executor: register with the factory server, claim steps one at a
time, run each, and report the result. Exits 0 when the server has nothing
left to hand out. On SIGTERM the step in hand is released, which counts no
attempt.`,
		env: `  FACTORY_API_TOKEN    bearer token when --token-file is not set: for a worker
                       outside Kubernetes, against a server without --launcher
  OTEL_EXPORTER_OTLP_ENDPOINT
                       when set, spans are exported there over OTLP/HTTP, with
                       the other OTEL_EXPORTER_OTLP_* settings. Unset, nothing
                       is exported (docs/observability.md).`,
		fromEnv: true,
		setup:   workerSetup,
	}
}

// harnessCheckTimeout bounds checking that the agent CLIs can run.
const harnessCheckTimeout = 30 * time.Second

func workerSetup(fs *flag.FlagSet) runner {
	url := fs.String("url", "", "the factory server `URL` (required)")
	tokenFile := fs.String("token-file", "", "`file` holding the pod's projected ServiceAccount token, sent once to register; the server answers with the worker's credential")
	name := fs.String("sandbox", "", "the worker's `name`, the sandbox it runs in (default: the host name)")
	sandboxKey := fs.String("sandbox-key", "", "claim only this chain's steps (<item id>/<owner>/<repo>)")
	workDir := fs.String("work-dir", "", "`directory` where checkouts live (default $TMPDIR/factory-worker)")
	cloneDir := fs.String("clone-dir", "", "`directory` where worker-private bare clones live (default: --work-dir)")
	sessionSocket := fs.String("session-socket", "", "Unix domain `socket` of the session container's session-agent; when set, agent sessions and the gate run there instead of as children")
	harnesses := fs.String("harnesses", "claude-code,grok", "agent CLIs to use, in order; those not installed or not logged in are skipped")
	gitURL := fs.String("git-url", "https://github.com", "base `URL` of clone URLs, <git-url>/<owner>/<repo>.git")
	githubAPI := fs.String("github-api-url", codehost.DefaultGitHubAPI, "GitHub REST API base `URL`")
	contained := fs.Bool("contained", false, "the worker has a container of its own (a sandbox Job): refuse to start unless sessions cannot read it, "+
		"and kill every other process before git gets a code host token. Never on a shared machine")
	modelProxy := fs.Bool("model-proxy", false, "route Anthropic sessions through the factory server's model API proxy using the per-sandbox token issued at registration")
	return func(ctx context.Context, _ []string, s streams) int {
		stderr := s.err
		if *workDir == "" {
			*workDir = filepath.Join(os.TempDir(), "factory-worker")
		}
		// git runs in subdirectories, where a relative path means something else.
		abs, err := filepath.Abs(*workDir)
		if err != nil {
			fmt.Fprintf(stderr, "factory worker: --work-dir %q: %v\n", *workDir, err)
			return 2
		}
		*workDir = abs
		if *cloneDir != "" {
			absClone, err := filepath.Abs(*cloneDir)
			if err != nil {
				fmt.Fprintf(stderr, "factory worker: --clone-dir %q: %v\n", *cloneDir, err)
				return 2
			}
			*cloneDir = absClone
		}
		if *url == "" {
			fmt.Fprint(stderr, "factory worker: set --url (or FACTORY_URL) to the factory server, e.g. --url http://127.0.0.1:8080\nRun 'factory worker --help' for usage.\n")
			return 2
		}
		if *name == "" {
			host, err := os.Hostname()
			if err != nil {
				fmt.Fprintf(stderr, "factory worker: no host name (%v); set --sandbox (or FACTORY_SANDBOX)\n", err)
				return 2
			}
			*name = host
		}
		var execRunner sessionexec.Runner
		if *sessionSocket != "" {
			execRunner = sessionexec.NewClient(*sessionSocket)
		}
		chosen, err := pickHarnesses(*harnesses, execRunner)
		if err != nil {
			fmt.Fprintf(stderr, "factory worker: %v\nRun 'factory worker --help' for usage.\n", err)
			return 2
		}
		checkCtx, cancel := context.WithTimeout(ctx, harnessCheckTimeout)
		var ready []harness.Harness
		var problems []string
		for _, h := range chosen {
			if err := h.Check(checkCtx); err != nil {
				if *modelProxy && h.Name() == "claude-code" && errors.Is(err, harness.ErrNotLoggedIn) {
					ready = append(ready, h)
					continue
				}
				problems = append(problems, fmt.Sprintf("%s: %v", h.Name(), err))
				continue
			}
			ready = append(ready, h)
		}
		cancel()
		if len(ready) == 0 {
			fmt.Fprintf(stderr, "factory worker: no agent harness can run:\n  %s\nInstall and log in to one of them, then start the worker again.\n", strings.Join(problems, "\n  "))
			return 1
		}

		logger := slog.New(telemetry.LogHandler(slog.NewJSONHandler(stderr, nil)))
		tracing, err := telemetry.NewTracing(ctx, "factory-worker", version)
		if err != nil {
			fmt.Fprintf(stderr, "factory worker: %v. Fix the OTEL_EXPORTER_OTLP_* settings, or unset %s to trace nothing.\n", err, telemetry.EndpointEnv)
			return 1
		}
		defer shutdownTracing(ctx, tracing, logger)
		err = worker.Run(ctx, worker.Config{
			Client:        &worker.Client{URL: *url, Token: bearer(*tokenFile), Propagator: tracing.Propagator},
			Tracer:        tracing.Provider.Tracer(telemetry.TracerName),
			Name:          *name,
			Version:       version,
			SandboxKey:    *sandboxKey,
			WorkDir:       *workDir,
			CloneDir:      *cloneDir,
			SessionSocket: *sessionSocket,
			Runner:        execRunner,
			Harnesses:     ready,
			GitURL:        *gitURL,
			Host: func(repo string, tokens func(context.Context) (string, error)) codehost.Host {
				return codehost.GitHub{API: *githubAPI, Repo: repo, Tokens: tokens}
			},
			Output:     stderr,
			Log:        logger,
			Contained:  *contained,
			ModelProxy: *modelProxy,
		})
		if err != nil {
			logger.Error("worker stopped", "err", err)
			return 1
		}
		return 0
	}
}

// pickHarnesses returns the named harnesses, in order, wired to runner.
func pickHarnesses(list string, runner sessionexec.Runner) ([]harness.Harness, error) {
	var out []harness.Harness
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		all := harness.All()
		i := slices.IndexFunc(all, func(h harness.Harness) bool { return h.Name() == name })
		if i < 0 {
			return nil, fmt.Errorf("--harnesses: unknown harness %q; use claude-code, grok, or both", name)
		}
		h := all[i]
		switch h := h.(type) {
		case *harness.ClaudeCode:
			h.Runner = runner
		case *harness.Grok:
			h.Runner = runner
		}
		out = append(out, h)
	}
	return out, nil
}

// bearer returns the token source until the worker registers: the file,
// read when asked, or FACTORY_API_TOKEN.
func bearer(file string) func() (string, error) {
	if file == "" {
		token := os.Getenv(apiTokenEnv)
		return func() (string, error) { return token, nil }
	}
	return func() (string, error) {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read --token-file: %w; check that the token is mounted at %s", err, file)
		}
		return strings.TrimSpace(string(data)), nil
	}
}
