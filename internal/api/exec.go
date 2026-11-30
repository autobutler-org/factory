package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/gorilla/websocket"
)

const (
	// maxExecSession bounds one exec session; it is ended after this long.
	maxExecSession = time.Hour
	// execWriteTimeout bounds sending one message to the client.
	execWriteTimeout = 10 * time.Second
)

// exec is GET /api/v1/work/{id}/exec: a WebSocket bridge to
// sandbox.Runtime.Exec in the sandbox of the cluster worker running a step of
// the item (#12). The start and the end of every session are work_events,
// recorded as the caller; the protocol is in apiclient (ExecStdin and the
// rest).
func (h handlers) exec(w http.ResponseWriter, r *http.Request) {
	if !h.sandboxesOn(w, r) {
		return
	}
	q := r.URL.Query()
	command := q["command"]
	if len(command) == 0 {
		command = []string{"/bin/sh"} // a session without a command opens a shell (decision 0001)
	}
	tty := q.Get("tty") == "true"
	id, who := r.PathValue("id"), actor(r)
	name, err := h.cfg.Work.StartExec(r.Context(), id, q.Get("sandbox"), command, tty, who)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	log := h.cfg.Logger.With("principal", who.ID, "work_item_id", id, "sandbox", name)
	log.InfoContext(r.Context(), "exec session started", "command", command, "tty", tty)
	start := time.Now()
	res := h.bridge(w, r, id, name, sandbox.ExecRequest{Command: command, TTY: tty})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), execWriteTimeout)
	defer cancel()
	if err := h.cfg.Work.EndExec(ctx, id, name, time.Since(start), res.ExitCode, res.Error, who); err != nil {
		log.ErrorContext(ctx, "record the end of an exec session", "err", err)
	}
	log.InfoContext(ctx, "exec session ended", "duration", time.Since(start), "exit_code", res.ExitCode, "error", res.Error)
}

// bridge checks the sandbox serves the item, upgrades the request, and runs
// the session. Before the upgrade it answers a refusal itself.
func (h handlers) bridge(w http.ResponseWriter, r *http.Request, id, name string, req sandbox.ExecRequest) apiclient.ExecResult {
	sb, err := h.cfg.Sandboxes.Status(r.Context(), name)
	if err == nil && !itemSandbox(sb, id) {
		err = fmt.Errorf("sandbox %s does not serve work item %s: %w", name, id, sandbox.ErrNotFound)
	}
	if err == nil && sb.Phase != sandbox.PhaseRunning {
		err = fmt.Errorf("sandbox %s is %s: %w", name, sb.Phase, sandbox.ErrNotRunning)
	}
	if err != nil {
		writeError(w, r, http.StatusConflict, "no_sandbox", err.Error()+". A sandbox can be entered only while it runs a step of the item", nil)
		return apiclient.ExecResult{ExitCode: -1, Error: err.Error()}
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return apiclient.ExecResult{ExitCode: -1, Error: "websocket upgrade: " + err.Error()}
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(r.Context(), maxExecSession)
	defer cancel()
	stdin, stdinW := io.Pipe()
	defer stdin.Close()
	go func() {
		// The client going away ends the session.
		defer cancel()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				_ = stdinW.CloseWithError(err)
				return
			}
			switch {
			case len(data) == 0 || data[0] != apiclient.ExecStdin:
			case len(data) == 1:
				_ = stdinW.Close()
			default:
				_, _ = stdinW.Write(data[1:])
			}
		}
	}()
	out := &wsWriter{conn: conn, mu: &sync.Mutex{}, channel: apiclient.ExecStdout}
	req.Stdin, req.Stdout, req.Stderr = stdin, out, &wsWriter{conn: conn, mu: out.mu, channel: apiclient.ExecStderr}
	err = h.cfg.Sandboxes.Exec(ctx, name, req)

	res := apiclient.ExecResult{}
	var exit interface{ ExitStatus() int }
	switch {
	case errors.As(err, &exit):
		res.ExitCode = exit.ExitStatus()
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		res = apiclient.ExecResult{ExitCode: -1, Error: fmt.Sprintf("the session reached its %s limit", maxExecSession)}
	case err != nil:
		res = apiclient.ExecResult{ExitCode: -1, Error: err.Error()}
	}
	raw, _ := json.Marshal(res)
	_ = out.send(apiclient.ExecExit, raw)
	return res
}

// wsWriter sends what is written to it as messages on one channel of the
// exec protocol. Writers of one connection share mu.
type wsWriter struct {
	conn    *websocket.Conn
	mu      *sync.Mutex
	channel byte
}

func (w *wsWriter) Write(p []byte) (int, error) {
	if err := w.send(w.channel, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *wsWriter) send(channel byte, p []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(execWriteTimeout))
	return w.conn.WriteMessage(websocket.BinaryMessage, append([]byte{channel}, p...))
}
