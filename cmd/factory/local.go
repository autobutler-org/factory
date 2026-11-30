package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/plan"
	"golang.org/x/term"
)

// The commands a developer works an item locally with (#12).

func workClaimCommand() command {
	return command{
		name:    "work claim",
		args:    "<id>",
		summary: "Claim a ready work item for your own machine.",
		about: `Claim a ready work item for your own machine. The item moves to in_progress,
held by your local worker (named after your API token), and the cluster stops
working on it. The claim has a lease, as every claim does: unless your worker
heartbeats, the item goes back to ready when the lease ends. Give it back with
'factory work release'.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work claim"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				item, err := c.ClaimLocal(ctx, id)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "illegal_transition" && apiErr.CurrentState == "in_progress":
					fmt.Fprintf(s.err, "factory %s: %s is already being worked. Run 'factory work show %s' to see who holds it; "+
						"an admin can take it with 'factory work steal %s'.\n", name, id, id, id)
					return 1
				case errors.As(err, &apiErr) && apiErr.Code == "illegal_transition":
					fmt.Fprintf(s.err, "factory %s: %s is %s; only a ready item can be claimed. "+
						"If it should be worked now, run 'factory work move %s ready' first.\n", name, id, apiErr.CurrentState, id)
					return 1
				case errors.As(err, &apiErr) && apiErr.Code == "unfinished_dependencies":
					fmt.Fprintf(s.err, "factory %s: %s. Run 'factory work show %s' to see what it waits on.\n", name, apiErr.Message, id)
					return 1
				case err != nil:
					return c.fail(s, err, findItem)
				}
				if c.json {
					return printJSON(s, item)
				}
				fmt.Fprintf(s.out, "Claimed %s: %s\n", item.ID, item.Title)
				if item.LeaseExpiresAt != nil {
					fmt.Fprintf(s.out, "The lease ends at %s UTC unless your worker heartbeats; then the item goes back to ready.\n", when(*item.LeaseExpiresAt))
				}
				fmt.Fprintf(s.out, "Next: 'factory work checkout %s' prints the setup; 'factory work release %s' gives it back.\n", item.ID, item.ID)
				return 0
			}
		},
	}
}

func workReleaseCommand() command {
	return command{
		name:    "work release",
		args:    "<id>",
		summary: "Give back a work item you claimed.",
		about: `Give back a work item you hold under a local claim. It moves back to ready,
not counted as an attempt, and the factory may hand it out again.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			reason := fs.String("reason", "", "why, recorded on the item's timeline")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work release"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				item, err := c.ReleaseLocal(ctx, id, *reason)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "not_claimant":
					fmt.Fprintf(s.err, "factory %s: you do not hold %s; only the holder of a claim can release it. "+
						"Run 'factory work show %s' to see who holds it, or 'factory work claim %s' to claim it if it is ready.\n", name, id, id, id)
					return 1
				case errors.As(err, &apiErr) && apiErr.Code == "lease_expired":
					fmt.Fprintf(s.err, "factory %s: your claim on %s ran out and there is nothing to release. "+
						"Run 'factory work claim %s' to claim it again.\n", name, id, id)
					return 1
				case err != nil:
					return c.fail(s, err, findItem)
				}
				if c.json {
					return printJSON(s, item)
				}
				fmt.Fprintf(s.out, "Released %s; it is %s.\n", item.ID, item.State)
				return 0
			}
		},
	}
}

func workStealCommand() command {
	return command{
		name:    "work steal",
		args:    "<id>",
		summary: "Take an in-progress work item from whoever works it (admin).",
		about: `Take an in_progress work item from the worker that holds it, a cluster
worker or another person's local claim, and hold it under your own local
claim. The former holder finds it gone at its next heartbeat and is refused on
its next report. The item's timeline records you and the workers it was taken
from. Needs the admin role.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work steal"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				item, err := c.Steal(ctx, id)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "not_stealable":
					fmt.Fprintf(s.err, "factory %s: %s. To take a ready item, run 'factory work claim %s'; "+
						"'factory work show %s' shows its state.\n", name, apiErr.Message, id, id)
					return 1
				case err != nil:
					return c.fail(s, err, findItem)
				}
				if c.json {
					return printJSON(s, item)
				}
				fmt.Fprintf(s.out, "Took %s: %s\n", item.ID, item.Title)
				fmt.Fprintf(s.out, "Next: 'factory work checkout %s' prints the setup; 'factory work release %s' gives it back.\n", item.ID, item.ID)
				return 0
			}
		},
	}
}

func workCheckoutCommand() command {
	return command{
		name:    "work checkout",
		args:    "<id>",
		summary: "Print the setup to work a claimed item locally.",
		about: `Print what you need to work a locally claimed item: the commands that clone
each of its repositories and switch to the branch a worker would use, and
the item's title, source link and body. It runs nothing.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work checkout"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				item, err := c.Work(ctx, id)
				if err != nil {
					return c.fail(s, err, findItem)
				}
				if item.State != "in_progress" || item.ClaimedBy == nil {
					fmt.Fprintf(s.err, "factory %s: %s is not claimed locally (it is %s). Run 'factory work claim %s' first, "+
						"or 'factory work steal %s' to take it from a cluster worker.\n", name, id, item.State, id, id)
					return 1
				}
				if len(item.Repos) == 0 {
					fmt.Fprintf(s.err, "factory %s: %s names no repository, so there is nothing to clone. "+
						"Add one in its tracker, or run 'factory work show %s' for what it asks.\n", name, id, id)
					return 1
				}
				branch := plan.BranchName(item.ID, item.Title)
				if c.json {
					return printJSON(s, map[string]any{"item": item, "branch": branch, "commands": checkoutCommands(item, branch)})
				}
				printCheckout(s, item, branch)
				return 0
			}
		},
	}
}

// checkoutCommands clones each repository of the item and switches to the
// item's branch, the remote one when a worker pushed it already.
func checkoutCommands(item db.WorkItem, branch string) []string {
	out := make([]string, 0, len(item.Repos))
	for _, repo := range item.Repos {
		out = append(out, fmt.Sprintf("git clone https://github.com/%s.git && cd %s && { git switch %s 2>/dev/null || git switch -c %s; } && cd ..",
			repo, path.Base(repo), branch, branch))
	}
	return out
}

func printCheckout(s streams, item db.WorkItem, branch string) {
	fmt.Fprintf(s.out, "# %s\n", item.Title)
	if u := deref(item.ExternalUrl); u != "" {
		fmt.Fprintf(s.out, "# %s\n", u)
	}
	fmt.Fprintf(s.out, "# Work item %s, branch %s\n", item.ID, branch)
	for _, cmd := range checkoutCommands(item, branch) {
		fmt.Fprintln(s.out, cmd)
	}
	if body := strings.TrimSpace(item.Body); body != "" {
		fmt.Fprintln(s.out)
		for line := range strings.SplitSeq(body, "\n") {
			fmt.Fprintln(s.out, strings.TrimRight("# "+line, " "))
		}
	}
}

// logPoll is how often 'work logs -f' asks for new lines.
const logPoll = 2 * time.Second

func workLogsCommand() command {
	return command{
		name:    "work logs",
		args:    "<id>",
		summary: "Print the log of the sandbox working an item.",
		about: `Print the last lines of the worker log of the sandbox working an item: its
newest running sandbox, or its newest one when none is running. With
--follow, keep printing new lines until interrupted. --output json prints
each line as one JSON object.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			follow := fs.Bool("follow", false, "keep printing new lines until interrupted")
			fs.BoolVar(follow, "f", false, "short for --follow")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work logs"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				all, err := c.Sandboxes(ctx, id)
				if err != nil {
					return c.fail(s, err, findItem)
				}
				sb, ok := pickSandbox(all)
				if !ok {
					fmt.Fprintf(s.err, "factory %s: %s has no sandbox: one runs only while a cluster worker works the item, "+
						"and is removed a while after it ends. Run 'factory work show %s' to see its state.\n", name, id, id)
					return 1
				}
				return c.printLogs(ctx, s, id, sb.Name, *follow)
			}
		},
	}
}

// pickSandbox is the newest live sandbox, or the newest one.
func pickSandbox(all []apiclient.Sandbox) (apiclient.Sandbox, bool) {
	if len(all) == 0 {
		return apiclient.Sandbox{}, false
	}
	for _, sb := range slices.Backward(all) {
		if sb.Phase.Live() {
			return sb, true
		}
	}
	return all[len(all)-1], true
}

func (c *client) printLogs(ctx context.Context, s streams, id, sandbox string, follow bool) int {
	cursor, pending := "", ""
	for {
		page, err := c.SandboxLogs(ctx, id, sandbox, cursor)
		switch {
		case ctx.Err() != nil:
			return 0
		case err != nil:
			return c.fail(s, err, "Run 'factory work show "+id+"' to see its state.")
		}
		for _, l := range page.Lines {
			if c.json {
				_ = json.NewEncoder(s.out).Encode(l)
				continue
			}
			fmt.Fprintln(s.out, l.Text)
		}
		if page.Pending != nil && page.Pending.Reason != pending {
			pending = page.Pending.Reason
			fmt.Fprintf(s.err, "Sandbox %s has not started: %s %s\n", sandbox, page.Pending.Reason, page.Pending.Message)
		}
		if page.Cursor != "" {
			cursor = page.Cursor
		}
		if page.More && page.Cursor != "" {
			continue
		}
		if !follow {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(logPoll):
		}
	}
}

func workExecCommand() command {
	return command{
		name:    "work exec",
		args:    "<id>",
		rest:    "[-- command...]",
		summary: "Open a shell, or run a command, in the sandbox working an item (admin).",
		about: `Open a shell, or run the command after --, in the sandbox of the cluster
worker running a step of the item. The server opens the session under its own
service account and records who, when, which sandbox and the command on the
item's timeline, and when it ended. In a terminal the session gets one (its
size is fixed at the remote default); otherwise input is piped through. The
exit code is the command's. A session ends after an hour. Needs the admin
role.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			sb := fs.String("sandbox", "", "the sandbox `name` to enter, when several work the item; without it the refusal names them")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work exec"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				opts := apiclient.ExecOptions{Sandbox: *sb, Command: args[1:], Stdin: s.in, Stdout: s.out, Stderr: s.err}
				if f, ok := s.in.(*os.File); ok && s.interactive {
					old, err := term.MakeRaw(int(f.Fd()))
					if err == nil {
						defer func() { _ = term.Restore(int(f.Fd()), old) }()
						opts.TTY = true
					}
				}
				res, err := c.Exec(ctx, id, opts)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "no_sandbox":
					fmt.Fprintf(s.err, "factory %s: %s. A sandbox exists only while a cluster worker runs a step of the item: "+
						"run 'factory work show %s' to see its state, or 'factory work logs %s' for the last sandbox's log.\n", name, apiErr.Message, id, id)
					return 1
				case errors.As(err, &apiErr) && apiErr.Code == "invalid_request" && *sb == "":
					fmt.Fprintf(s.err, "factory %s: %s. Pass --sandbox with one of them.\n", name, apiErr.Message)
					return 1
				case errors.Is(err, context.Canceled):
					return 1
				case err != nil:
					return c.fail(s, err, findItem)
				case res.Error != "":
					fmt.Fprintf(s.err, "factory %s: the session ended without an exit code: %s. Run 'factory work show %s' "+
						"to see whether the sandbox still works the item.\n", name, res.Error, id)
					return 1
				}
				return min(max(res.ExitCode, 0), 255)
			}
		},
	}
}
