package work

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/jackc/pgx/v5"
)

// Exec session events (#12).
const (
	EventExecStarted = "exec_started"
	EventExecEnded   = "exec_ended"
)

// ErrNoSandbox is returned when an exec session has no sandbox to go into:
// no cluster worker holds a running step of the item.
var ErrNoSandbox = errors.New("no sandbox to exec into")

// StartExec decides which sandbox an exec session into the item goes to and
// records its start as actor. Only the sandbox of a cluster worker that holds
// a running step of the item's current graph qualifies; the worker is named
// after its sandbox. want names one of them, and must when there are several.
func (s *Service) StartExec(ctx context.Context, id, want string, command []string, tty bool, actor Actor) (string, error) {
	if len(command) == 0 || slices.Contains(command, "") {
		return "", fmt.Errorf("%w: an exec session needs a command, with no empty words", ErrInvalid)
	}
	var name string
	err := s.inTx(ctx, func(q *db.Queries) error {
		item, err := q.GetItemForUpdate(ctx, id)
		if err != nil {
			return notFound(err, "work item "+id)
		}
		names, err := sandboxHolders(ctx, q, item.ID)
		if err != nil {
			return err
		}
		switch {
		case len(names) == 0:
			return fmt.Errorf("work item %s is %s and no cluster worker holds a step of it now: %w", id, item.State, ErrNoSandbox)
		case want != "" && !slices.Contains(names, want):
			return fmt.Errorf("sandbox %s does not hold a step of work item %s; these do: %s: %w", want, id, strings.Join(names, ", "), ErrNoSandbox)
		case want == "" && len(names) > 1:
			return fmt.Errorf("%w: work item %s has %d sandboxes (%s); choose one", ErrInvalid, id, len(names), strings.Join(names, ", "))
		case want != "":
			name = want
		default:
			name = names[0]
		}
		_, err = writeEvent(ctx, q, id, actor, EventExecStarted, "", "", map[string]any{"sandbox": name, "command": command, "tty": tty})
		return err
	})
	return name, err
}

// EndExec records the end of an exec session StartExec began: how long it
// ran, the command's exit code, and the error that ended it, if any.
func (s *Service) EndExec(ctx context.Context, id, sandbox string, d time.Duration, exitCode int, errText string, actor Actor) error {
	payload := map[string]any{"sandbox": sandbox, "duration_seconds": d.Seconds(), "exit_code": exitCode}
	if errText != "" {
		payload["error"] = errText
	}
	_, err := writeEvent(ctx, db.New(s.pool), id, actor, EventExecEnded, "", "", payload)
	return err
}

// sandboxHolders names the cluster workers holding a running step of the
// item's current graph, in plan order.
func sandboxHolders(ctx context.Context, q *db.Queries, itemID string) ([]string, error) {
	g, err := q.CurrentGraph(ctx, itemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read graph: %w", err)
	}
	steps, err := q.ListSteps(ctx, g.ID)
	if err != nil {
		return nil, fmt.Errorf("list steps: %w", err)
	}
	var names []string
	for _, st := range steps {
		if st.State != plan.Running || st.ClaimedBy == nil {
			continue
		}
		w, err := q.GetWorker(ctx, *st.ClaimedBy)
		if err != nil {
			return nil, fmt.Errorf("read worker %s: %w", *st.ClaimedBy, err)
		}
		if w.Kind == WorkerCluster && !slices.Contains(names, w.Name) {
			names = append(names, w.Name)
		}
	}
	return names, nil
}
