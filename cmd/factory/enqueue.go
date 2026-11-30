package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/work"
)

func workEnqueueCommand() command {
	return command{
		name:    "work enqueue",
		args:    "[<url>]",
		summary: "Enqueue work by value, by tracker URL, or a batch from a JSONL file.",
		about: `Enqueue one work item by value: --title and the other flags, or --file with
the JSON body POST /api/v1/work takes (docs/api.md). Enqueueing an item that
exists, by --source and --external-id or by --idempotency-key, returns it and
creates nothing.

With <url>, enqueue by reference: the server reads the item's title, body,
repository and URL from its tracker, such as
https://github.com/OWNER/REPO/issues/NUMBER. --state, --priority,
--blocked-by and --requires still apply.

--from-file enqueues a batch: one such JSON item per line, sent 100 to a
request (POST /api/v1/work:batch). Each line is enqueued or refused on its
own; the refused ones are named by line, and the command then exits 1.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			file := fs.String("file", "", "read the item from this JSON `file`; - reads stdin. No other item flag may be given with it")
			fromFile := fs.String("from-file", "", "enqueue a batch: one JSON item per line of this JSONL `file`; - reads stdin. No other item flag may be given with it")
			title := fs.String("title", "", "the item's `title` (required without --file or --from-file)")
			body := fs.String("body", "", "the item's description, the brief an agent works from")
			repos := fs.String("repos", "", "comma-separated `repositories` (owner/name) the work changes")
			source := fs.String("source", "", "the tracker the item comes from, such as github")
			externalID := fs.String("external-id", "", "the item's `ID` in its source, such as autobutler-org/quark#123")
			externalURL := fs.String("external-url", "", "the item's `URL` in its source")
			state := fs.String("state", "", "design or ready (the server's default is ready)")
			priority := fs.Int("priority", 0, "higher is handed out first")
			blockedBy := fs.String("blocked-by", "", "comma-separated `items` (IDs or source:external_id) that must finish first")
			requires := fs.String("requires", "", "comma-separated `capabilities` a worker needs, such as claude")
			key := fs.String("idempotency-key", "", "a `key` for work with no source: a repeat with the same key creates nothing")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work enqueue"
				// itemFlags are the item flags given besides from.
				itemFlags := func(from string) []string {
					given := []string{}
					fs.Visit(func(f *flag.Flag) {
						if f.Name != from && f.Name != "server" && f.Name != "output" && f.Name != "idempotency-key" {
							given = append(given, "--"+f.Name)
						}
					})
					return given
				}
				if *fromFile != "" {
					if given := append(itemFlags("from-file"), args...); len(given) > 0 {
						return usageError(s, name, "--from-file holds the items; drop "+strings.Join(given, " ")+" or put it in the file")
					}
					items, lines, err := readItems(*fromFile, s.in)
					if err != nil {
						fmt.Fprintf(s.err, "factory %s: %v\n", name, err)
						return 1
					}
					c, code := cf.connect(ctx, s, name)
					if c == nil {
						return code
					}
					return enqueueBatches(ctx, c, s, items, lines, *key)
				}
				var item any
				switch {
				case len(args) == 1:
					given := slices.DeleteFunc(itemFlags(""), func(f string) bool {
						return slices.Contains([]string{"--state", "--priority", "--blocked-by", "--requires"}, f)
					})
					if len(given) > 0 {
						return usageError(s, name, "the tracker fills the item from <url>; drop "+strings.Join(given, " ")+", or enqueue by value without <url>")
					}
					if *state != "" && *state != work.Design && *state != work.Ready {
						return usageError(s, name, fmt.Sprintf("--state %q: new work starts in design or ready", *state))
					}
					item = map[string]any{
						"ref": args[0], "state": *state, "priority": *priority,
						"blocked_by": splitList(*blockedBy), "requires": splitList(*requires),
					}
				case *file != "":
					if given := itemFlags("file"); len(given) > 0 {
						return usageError(s, name, "--file holds the whole item; drop "+strings.Join(given, " ")+" or put it in the file")
					}
					raw, err := readItem(*file, s.in)
					if err != nil {
						fmt.Fprintf(s.err, "factory %s: %v\n", name, err)
						return 1
					}
					item = raw
				default:
					if strings.TrimSpace(*title) == "" {
						return usageError(s, name, "give the item a --title, or pass --file with its JSON")
					}
					if *state != "" && *state != work.Design && *state != work.Ready {
						return usageError(s, name, fmt.Sprintf("--state %q: new work starts in design or ready", *state))
					}
					item = map[string]any{
						"title": *title, "body": *body, "repos": splitList(*repos), "source": *source,
						"external_id": *externalID, "external_url": *externalURL, "state": *state,
						"priority": *priority, "blocked_by": splitList(*blockedBy), "requires": splitList(*requires),
					}
				}
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				res, err := c.Enqueue(ctx, item, *key)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				if c.json {
					return printJSON(s, res)
				}
				switch {
				case res.Created:
					fmt.Fprintf(s.out, "Enqueued %s: %s (%s)\n", res.Item.ID, res.Item.Title, res.Item.State)
				case res.Changed:
					fmt.Fprintf(s.out, "Already enqueued %s: %s (%s); title and body refreshed\n", res.Item.ID, res.Item.Title, res.Item.State)
				default:
					fmt.Fprintf(s.out, "Already enqueued %s: %s (%s); left as it was: %s\n", res.Item.ID, res.Item.Title, res.Item.State, res.Reason)
				}
				return 0
			}
		},
	}
}

// enqueueBatches sends items in batches of api.MaxBatch and prints each
// one's result by its line in the file. A refused item is named on stderr,
// and makes the exit code 1. With an idempotency key, batch n is sent with
// key "<key>/<n>".
func enqueueBatches(ctx context.Context, c *client, s streams, items []json.RawMessage, lines []int, key string) int {
	type lineResult struct {
		Line int `json:"line"`
		apiclient.BatchResult
	}
	var all []lineResult
	refused := 0
	for start := 0; start < len(items); start += api.MaxBatch {
		end := min(start+api.MaxBatch, len(items))
		batchKey := ""
		if key != "" {
			batchKey = fmt.Sprintf("%s/%d", key, start/api.MaxBatch)
		}
		results, err := c.EnqueueBatch(ctx, items[start:end], batchKey)
		if err != nil {
			if start > 0 {
				fmt.Fprintf(s.err, "factory %s: the items before line %d were sent; the rest were not.\n", c.name, lines[start])
			}
			return c.fail(s, err, olderServer)
		}
		for _, r := range results {
			line := lines[start+r.Index]
			all = append(all, lineResult{Line: line, BatchResult: r})
			switch {
			case r.Error != nil:
				refused++
				fmt.Fprintf(s.err, "factory %s: line %d: %s (%s)\n", c.name, line, r.Error.Message, r.Error.Code)
			case c.json:
			case r.Created:
				fmt.Fprintf(s.out, "line %d: enqueued %s: %s (%s)\n", line, r.Item.ID, r.Item.Title, r.Item.State)
			case r.Changed:
				fmt.Fprintf(s.out, "line %d: already enqueued %s: %s (%s); title and body refreshed\n", line, r.Item.ID, r.Item.Title, r.Item.State)
			default:
				fmt.Fprintf(s.out, "line %d: already enqueued %s: %s (%s); left as it was: %s\n", line, r.Item.ID, r.Item.Title, r.Item.State, r.Reason)
			}
		}
	}
	if c.json {
		if code := printJSON(s, all); code != 0 {
			return code
		}
	}
	if refused > 0 {
		fmt.Fprintf(s.err, "factory %s: %d of %d items were not enqueued. Fix those lines and run again with only them; "+
			"lines that were enqueued and carry a source and external_id are not duplicated.\n", c.name, refused, len(items))
		return 1
	}
	return 0
}

// readItems reads JSONL from path, or from in for "-": one JSON item per
// line, blank lines skipped. lines holds each item's line number.
func readItems(path string, in io.Reader) (items []json.RawMessage, lines []int, err error) {
	var raw []byte
	if path == "-" {
		raw, err = io.ReadAll(in)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read --from-file: %w. Point it at a JSONL file, or - for stdin", err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !json.Valid([]byte(line)) {
			return nil, nil, fmt.Errorf("line %d of --from-file %s is not JSON; fix it to hold one JSON object with the fields in docs/api.md. Nothing was sent", i+1, path)
		}
		items, lines = append(items, json.RawMessage(line)), append(lines, i+1)
	}
	if len(items) == 0 {
		return nil, nil, fmt.Errorf("--from-file %s holds no items; fix it to hold one JSON object per line", path)
	}
	return items, lines, nil
}

// readItem reads a JSON item from path, or from in for "-".
func readItem(path string, in io.Reader) (json.RawMessage, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(in)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read --file: %w. Point it at a JSON file, or - for stdin", err)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("--file %s is not JSON; fix it to hold one JSON object with the fields in docs/api.md", path)
	}
	return raw, nil
}

func workMoveCommand() command {
	return command{
		name:    "work move",
		args:    "<id> <state>",
		summary: "Ask to move a work item to another state.",
		about: `Ask the server to move a work item to another state. The state machine
decides; when it refuses, the states the item may move to are printed.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			reason := fs.String("reason", "", "why, recorded on the item's timeline")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "work move"
				id, to := args[0], args[1]
				if !slices.Contains(work.States(), to) {
					return usageError(s, name, fmt.Sprintf("%q is not a state; use one of %s", to, strings.Join(work.States(), ", ")))
				}
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				item, err := c.Transition(ctx, id, to, *reason)
				var apiErr *apiclient.Error
				switch {
				case errors.As(err, &apiErr) && apiErr.Code == "illegal_transition":
					fmt.Fprintf(s.err, "factory %s: %s cannot move from %s to %s. From %s it may move to: %s.\n"+
						"Run 'factory work move %s <state>' with one of those.\n",
						name, id, apiErr.CurrentState, to, apiErr.CurrentState, strings.Join(apiErr.Allowed, ", "), id)
					return 1
				case errors.As(err, &apiErr) && (apiErr.Code == "unfinished_dependencies" || apiErr.Code == "outputs_pending"):
					fmt.Fprintf(s.err, "factory %s: %s. Run 'factory work show %s' to see what it waits on.\n", name, apiErr.Message, id)
					return 1
				case err != nil:
					return c.fail(s, err, findItem)
				}
				if c.json {
					return printJSON(s, item)
				}
				fmt.Fprintf(s.out, "Moved %s to %s.\n", item.ID, item.State)
				return 0
			}
		},
	}
}
