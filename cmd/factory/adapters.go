package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/work"
)

func adaptersReplayCommand() command {
	return command{
		name:    "adapters replay",
		args:    "<delivery>",
		summary: "Apply a stored webhook delivery again.",
		about: `Ask the server to parse and apply a webhook delivery it stored again, after a
fix to its adapter, or when the server stopped while applying it. <delivery>
is the ID the sender gave it (GitHub shows it under the webhook's Recent
Deliveries). Its signature is not checked again. With --source api, it is a
recorded call to POST /api/v1/work or /api/v1/work:batch (the server's log
names its ID), which is enqueued again. Prints the result: applied, ignored
or rejected, and why.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			source := fs.String("source", "github", "the `source` the delivery came from, as in /webhooks/{source}")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "adapters replay"
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				id := args[0]
				out, err := c.ReplayDelivery(ctx, *source, id)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "adapter_not_configured":
					fmt.Fprintf(s.err, "factory %s: the server has no %s adapter. Start it with that source's webhook secret (see docs/adapters.md), then run this again.\n", name, *source)
					return 1
				case err != nil:
					return c.fail(s, err, fmt.Sprintf("Check the delivery ID and --source: only a delivery whose signature held is stored, and the server's log names each one it received from %s.", *source))
				}
				if c.json {
					return printJSON(s, out)
				}
				fmt.Fprintf(s.out, "Replayed %s delivery %s: %s.\n", *source, id, out.Result)
				if out.Reason != "" {
					fmt.Fprintf(s.out, "Reason: %s\n", out.Reason)
				}
				if out.Result == work.InboundRejected {
					fmt.Fprintf(s.err, "factory %s: the %s adapter still cannot read delivery %s. Fix the adapter or the sender's webhook settings, then run this again.\n", name, *source, id)
					return 1
				}
				return 0
			}
		},
	}
}
