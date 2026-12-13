package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"syscall"
	"time"

	"github.com/autobutler-org/factory/internal/sessionexec"
)

func sessionAgentCommand() command {
	return command{
		name:    "session-agent",
		summary: "Run the session container command agent over a Unix socket.",
		about: `Listen on a Unix domain socket inside the worker pod's session container and
run agent sessions and repository gate commands on behalf of the worker
container. With --ping, check that a running session agent answers and exit 0.`,
		setup: sessionAgentSetup,
	}
}

const sessionPingTimeout = 2 * time.Second

func sessionAgentSetup(fs *flag.FlagSet) runner {
	socket := fs.String("socket", sessionexec.DefaultSocketPath, "Unix domain `socket` path")
	ping := fs.Bool("ping", false, "check that a session agent answers on --socket and exit")
	return func(ctx context.Context, _ []string, s streams) int {
		if *socket == "" {
			fmt.Fprint(s.err, "factory session-agent: --socket must not be empty\nRun 'factory session-agent --help' for usage.\n")
			return 2
		}
		if *ping {
			pingCtx, cancel := context.WithTimeout(ctx, sessionPingTimeout)
			err := sessionexec.Ping(pingCtx, *socket)
			cancel()
			if err != nil {
				fmt.Fprintf(s.err, "factory session-agent: %v. Check that the session container is running.\n", err)
				return 1
			}
			return 0
		}
		// Files created in the shared setgid workspace (gid 1000) stay group-writable
		// so the worker container (uid 1000) can read, stage, and delete them.
		syscall.Umask(0o002)
		srv := &sessionexec.Server{
			Socket: *socket,
			Log:    slog.New(slog.NewJSONHandler(s.err, nil)),
		}
		if err := srv.Serve(ctx); err != nil {
			fmt.Fprintf(s.err, "factory session-agent: %v\n", err)
			return 1
		}
		return 0
	}
}
