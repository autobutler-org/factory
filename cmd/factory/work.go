package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/work"
)

// findItem is the next step when an item is not found.
const findItem = "Run 'factory work list' to find an item's ID."

func workListCommand() command {
	return command{
		name:    "work list",
		summary: "List work items, highest priority first, then oldest.",
		about: `List work items, highest priority first, then oldest first. When more
items match than --limit, the next page's cursor is printed on stderr.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			state := fs.String("state", "", "only items in this `state`: "+strings.Join(work.States(), ", "))
			source := fs.String("source", "", "only items from this `source`, such as github")
			repo := fs.String("repo", "", "only items that change this `repository` (owner/name)")
			claimedBy := fs.String("claimed-by", "", "only items claimed by this worker `ID`")
			mine := fs.Bool("mine", false, "only items you have claimed locally")
			limit := fs.Int("limit", 0, "at most this many items; the server's default is 50 and its most 200")
			cursor := fs.String("cursor", "", "the `cursor` of the page to list, printed by the page before it")
			return func(ctx context.Context, _ []string, s streams) int {
				if *state != "" && !slices.Contains(work.States(), *state) {
					return usageError(s, "work list", fmt.Sprintf("--state %q is not a state; use one of %s", *state, strings.Join(work.States(), ", ")))
				}
				if *mine && *claimedBy != "" {
					return usageError(s, "work list", "use --mine or --claimed-by, not both")
				}
				c, code := cf.connect(ctx, s, "work list")
				if c == nil {
					return code
				}
				q := url.Values{}
				for k, v := range map[string]string{"state": *state, "source": *source, "repo": *repo, "claimed_by": *claimedBy, "cursor": *cursor} {
					if v != "" {
						q.Set(k, v)
					}
				}
				if *mine {
					q.Set("mine", "true")
				}
				if *limit != 0 {
					q.Set("limit", strconv.Itoa(*limit))
				}
				page, err := c.ListWork(ctx, q)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				if c.json {
					return printJSON(s, page)
				}
				if len(page.Items) == 0 {
					fmt.Fprintln(s.out, "No work items match.")
					return 0
				}
				t := newTable(s.out)
				fmt.Fprintln(t, "ID\tSTATE\tPRIORITY\tREPOS\tTITLE")
				for _, it := range page.Items {
					fmt.Fprintf(t, "%s\t%s\t%d\t%s\t%s\n", it.ID, it.State, it.Priority, strings.Join(it.Repos, ","), it.Title)
				}
				_ = t.Flush()
				if page.NextCursor != "" {
					fmt.Fprintf(s.err, "More items match: run again with --cursor %s\n", page.NextCursor)
				}
				return 0
			}
		},
	}
}

func workShowCommand() command {
	return command{
		name:    "work show",
		args:    "<id>",
		summary: "Show one work item with its step graph and event timeline.",
		about:   "Show one work item, its latest step graph, and its event timeline, oldest first.",
		env:     clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, args []string, s streams) int {
				c, code := cf.connect(ctx, s, "work show")
				if c == nil {
					return code
				}
				id := args[0]
				item, err := c.Work(ctx, id)
				if err != nil {
					return c.fail(s, err, findItem)
				}
				graph, err := c.Graph(ctx, id)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				events, err := c.Events(ctx, id)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				if c.json {
					return printJSON(s, map[string]any{"item": item, "graph": graph, "events": events})
				}
				printItem(s, item)
				printGraph(s, graph)
				printTimeline(s, events)
				return 0
			}
		},
	}
}

func printItem(s streams, it db.WorkItem) {
	t := newTable(s.out)
	state := it.State
	if it.StateReason != "" {
		state += " (" + it.StateReason + ")"
	}
	rows := [][2]string{
		{"ID", it.ID},
		{"Title", it.Title},
		{"State", state},
		{"Stage", it.Stage},
		{"Priority", strconv.Itoa(int(it.Priority))},
		{"Repos", strings.Join(it.Repos, ", ")},
		{"Source", strings.TrimSpace(deref(it.Source) + " " + deref(it.ExternalID))},
		{"URL", deref(it.ExternalUrl)},
		{"Requires", strings.Join(it.Requires, ", ")},
		{"Claimed by", deref(it.ClaimedBy)},
		{"Attempts", strconv.Itoa(int(it.Attempts))},
		{"Created", when(it.CreatedAt)},
		{"Updated", when(it.UpdatedAt)},
	}
	for _, r := range rows {
		if r[1] != "" {
			fmt.Fprintf(t, "%s:\t%s\n", r[0], r[1])
		}
	}
	_ = t.Flush()
	if body := strings.TrimSpace(it.Body); body != "" {
		fmt.Fprintf(s.out, "\n%s\n", body)
	}
}

func printGraph(s streams, g *work.GraphView) {
	if g == nil {
		fmt.Fprintln(s.out, "\nNot planned yet: no step graph.")
		return
	}
	fmt.Fprintf(s.out, "\nSteps (graph v%d, %s, %s):\n", g.Graph.Version, g.Graph.Template, g.Graph.State)
	keys := map[string]string{}
	for _, st := range g.Steps {
		keys[st.ID] = st.Key
	}
	deps := map[string][]string{}
	for _, e := range g.Edges {
		deps[e.StepID] = append(deps[e.StepID], keys[e.DependsOnID])
	}
	t := newTable(s.out)
	fmt.Fprintln(t, "  KEY\tKIND\tSTATE\tATTEMPTS\tAFTER")
	for _, st := range g.Steps {
		fmt.Fprintf(t, "  %s\t%s\t%s\t%d\t%s\n", st.Key, st.Kind, st.State, st.Attempts, strings.Join(deps[st.ID], ","))
	}
	_ = t.Flush()
}

func printTimeline(s streams, events []db.WorkEvent) {
	fmt.Fprintln(s.out, "\nTimeline:")
	t := newTable(s.out)
	for _, e := range events {
		what := e.Type
		if e.FromState != nil || e.ToState != nil {
			what = strings.Join(strings.Fields(e.Type+" "+deref(e.FromState)+" -> "+deref(e.ToState)), " ")
		}
		var payload struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(e.Payload, &payload)
		if payload.Reason != "" {
			what += ": " + payload.Reason
		}
		fmt.Fprintf(t, "  %s\t%s %s\t%s\n", when(e.At), e.ActorKind, e.ActorID, what)
	}
	_ = t.Flush()
}

func workPreviewCommand() command {
	return command{
		name:    "work preview",
		args:    "<id> [start|stop]",
		summary: "Show, start, or stop live previews for a work item.",
		about: `Show live previews for a work item, or start or stop one. Without an action,
prints the item's previews with their repository, state, URL, time remaining,
and commit SHA.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			repo := fs.String("repo", "", "target this `repository` (owner/name) when starting or stopping a preview")
			asJSON := fs.Bool("json", false, "write JSON output (short for --output json)")
			return func(ctx context.Context, args []string, s streams) int {
				action := ""
				if len(args) == 2 {
					action = args[1]
					if action != "start" && action != "stop" {
						return usageError(s, "work preview", fmt.Sprintf("unknown action %q; use start or stop, or omit to list previews", action))
					}
				}
				c, code := cf.connect(ctx, s, "work preview")
				if c == nil {
					return code
				}
				useJSON := c.json || *asJSON
				id := args[0]
				switch action {
				case "":
					previews, err := c.Previews(ctx, id)
					if err != nil {
						return c.fail(s, err, findItem)
					}
					if useJSON {
						return printJSON(s, map[string]any{"previews": previews})
					}
					if len(previews) == 0 {
						fmt.Fprintln(s.out, "No previews for this work item.")
						return 0
					}
					printPreviews(s, previews, time.Now())
					return 0
				case "start":
					step, err := c.StartPreview(ctx, id, *repo)
					if err != nil {
						return c.fail(s, err, findItem)
					}
					if useJSON {
						return printJSON(s, map[string]any{"step": step})
					}
					fmt.Fprintf(s.out, "Preview starting for %s (%s).\n", step.Key, step.State)
					return 0
				case "stop":
					stopped, err := c.StopPreview(ctx, id, *repo, "")
					if err != nil {
						return c.fail(s, err, findItem)
					}
					if useJSON {
						return printJSON(s, map[string]any{"stopped": stopped})
					}
					if len(stopped) == 0 {
						fmt.Fprintln(s.out, "No active previews to stop.")
						return 0
					}
					for _, p := range stopped {
						fmt.Fprintf(s.out, "Stopped preview for %s (%s).\n", p.Repo, p.PodName)
					}
					return 0
				}
				return 0
			}
		},
	}
}

func printPreviews(s streams, previews []work.Preview, now time.Time) {
	t := newTable(s.out)
	fmt.Fprintln(t, "REPO\tSTATE\tURL\tREMAINING\tCOMMIT")
	for _, p := range previews {
		previewURL := p.URL
		if previewURL == "" {
			previewURL = "-"
		}
		remaining := "-"
		if p.State == work.PreviewStarting || p.State == work.PreviewReady {
			remaining = formatRemaining(p.ExpiresAt.Sub(now))
		}
		commit := p.CommitSHA
		if len(commit) > 7 {
			commit = commit[:7]
		}
		if commit == "" {
			commit = "-"
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\n", p.Repo, p.State, previewURL, remaining, commit)
	}
	_ = t.Flush()
}

func formatRemaining(d time.Duration) string {
	if d <= 0 {
		return "expired"
	}
	if d < time.Minute {
		return "<1m"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	hours := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, mins)
}
