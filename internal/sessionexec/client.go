package sessionexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"time"
)

// Client executes commands over the session agent's Unix domain socket.
type Client struct {
	Socket string
}

var _ Runner = (*Client)(nil)

// NewClient returns a Client talking to the session agent at socket.
func NewClient(socket string) *Client {
	return &Client{Socket: socket}
}

// Ping verifies that a session agent is listening and responsive on socket.
func Ping(ctx context.Context, socket string) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return fmt.Errorf("connect to session agent at %s: %w", socket, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(`{"op":"ping"}` + "\n")); err != nil {
		return fmt.Errorf("write ping: %w", err)
	}
	var ev event
	if err := json.NewDecoder(conn).Decode(&ev); err != nil {
		return fmt.Errorf("read pong: %w", err)
	}
	if ev.Type != eventPong {
		return fmt.Errorf("unexpected ping reply %q", ev.Type)
	}
	return nil
}

// Run implements Runner. All writes to spec.Stdout and spec.Stderr happen
// sequentially on the caller's goroutine.
func (c *Client) Run(ctx context.Context, spec Spec) error {
	if len(spec.Argv) == 0 {
		return errors.New("sessionexec: empty command")
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return fmt.Errorf("connect to session agent at %s: %w", c.Socket, err)
	}
	defer conn.Close()

	var writeMu sync.Mutex
	sendJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		_, err = conn.Write(data)
		return err
	}

	envMode := spec.EnvMode
	if envMode == "" {
		envMode = EnvHarness
	}
	if err := sendJSON(request{
		Op:       opExec,
		Argv:     spec.Argv,
		Dir:      spec.Dir,
		EnvMode:  envMode,
		ExtraEnv: spec.ExtraEnv,
		Stdin:    spec.Stdin,
	}); err != nil {
		return fmt.Errorf("send exec request: %w", err)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = sendJSON(controlMsg{Type: msgCancel})
			timer := time.NewTimer(waitDelay)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				_ = conn.Close()
			}
		case <-done:
		}
	}()

	dec := json.NewDecoder(conn)
	for {
		var ev event
		if err := dec.Decode(&ev); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read session agent response: %w", err)
		}
		switch ev.Type {
		case eventStdout:
			if spec.Stdout != nil && len(ev.Data) > 0 {
				if _, err := spec.Stdout.Write(ev.Data); err != nil {
					return err
				}
			}
		case eventStderr:
			if spec.Stderr != nil && len(ev.Data) > 0 {
				if _, err := spec.Stderr.Write(ev.Data); err != nil {
					return err
				}
			}
		case eventExit:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ev.NotFound {
				return fmt.Errorf("%w: %s", exec.ErrNotFound, ev.Error)
			}
			if ev.WaitDelay && ev.Code == 0 {
				return exec.ErrWaitDelay
			}
			if ev.Code == -1 && ev.Error != "" {
				return errors.New(ev.Error)
			}
			if ev.Code != 0 {
				return &ExitError{Code: ev.Code}
			}
			return nil
		}
	}
}
