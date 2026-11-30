package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// The exec session protocol of GET /api/v1/work/{id}/exec (docs/api.md):
// after the WebSocket handshake, every message is binary, and its first
// byte says what the rest is.
const (
	// ExecStdin is input for the command, client to server. With nothing
	// after it, it closes the command's input.
	ExecStdin byte = 0
	// ExecStdout and ExecStderr are the command's output, server to client.
	ExecStdout byte = 1
	ExecStderr byte = 2
	// ExecExit is the last message, server to client: an ExecResult as JSON.
	ExecExit byte = 3
)

// ExecResult is how an exec session ended.
type ExecResult struct {
	// ExitCode is the command's exit code, or -1 when it did not exit on
	// its own (Error says why).
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

// ExecOptions is one exec session.
type ExecOptions struct {
	// Sandbox picks one of the item's sandboxes; empty means its only one.
	Sandbox string
	// Command is what to run; empty means the server's default, a shell.
	Command []string
	TTY     bool
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
}

// handshakeTimeout bounds opening an exec session.
const handshakeTimeout = 30 * time.Second

// Exec runs a command in the sandbox working an item, streaming o.Stdin to
// it and its output to o.Stdout and o.Stderr until it exits or ctx is
// canceled. A refusal before the session starts is an *Error.
func (c *Client) Exec(ctx context.Context, id string, o ExecOptions) (ExecResult, error) {
	u, err := url.Parse(strings.TrimSuffix(c.URL, "/") + "/api/v1/work/" + url.PathEscape(id) + "/exec")
	if err != nil {
		return ExecResult{}, fmt.Errorf("exec: %w", err)
	}
	u.Scheme = map[string]string{"http": "ws", "https": "wss"}[u.Scheme]
	q := url.Values{"command": o.Command}
	if o.Sandbox != "" {
		q.Set("sandbox", o.Sandbox)
	}
	if o.TTY {
		q.Set("tty", "true")
	}
	u.RawQuery = q.Encode()
	header := http.Header{}
	if c.Token != nil {
		token, err := c.Token()
		if err != nil {
			return ExecResult{}, err
		}
		if token != "" {
			header.Set("Authorization", "Bearer "+token)
		}
	}
	dialer := websocket.Dialer{HandshakeTimeout: handshakeTimeout, Proxy: http.ProxyFromEnvironment}
	conn, resp, err := dialer.DialContext(ctx, u.String(), header)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return ExecResult{}, fmt.Errorf("exec: %w", decodeError(resp.StatusCode, data))
		}
		return ExecResult{}, fmt.Errorf("exec: %w: %w. Check that the factory server is reachable at %s", ErrUnreachable, err, c.URL)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	go sendStdin(conn, o.Stdin)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ExecResult{}, ctx.Err()
			}
			return ExecResult{}, fmt.Errorf("exec: the session ended without an exit status: %w", err)
		}
		if len(data) == 0 {
			continue
		}
		var w io.Writer
		switch data[0] {
		case ExecStdout:
			w = o.Stdout
		case ExecStderr:
			w = o.Stderr
		case ExecExit:
			var res ExecResult
			if err := json.Unmarshal(data[1:], &res); err != nil {
				return ExecResult{}, fmt.Errorf("exec: read the exit status: %w", err)
			}
			return res, nil
		}
		if w != nil {
			if _, err := w.Write(data[1:]); err != nil {
				return ExecResult{}, fmt.Errorf("exec: write the output: %w", err)
			}
		}
	}
}

// sendStdin copies in to the session, then closes the command's input. It
// is the connection's only writer until the session ends.
func sendStdin(conn *websocket.Conn, in io.Reader) {
	if in != nil {
		buf := make([]byte, 32<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if conn.WriteMessage(websocket.BinaryMessage, append([]byte{ExecStdin}, buf[:n]...)) != nil {
					return
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return
			}
		}
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte{ExecStdin})
}
