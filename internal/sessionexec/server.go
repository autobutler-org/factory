package sessionexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
)

// Server listens on a Unix domain socket inside the session container and
// executes agent sessions and gate commands on behalf of the worker container.
// Commands are serialized one at a time.
type Server struct {
	// Socket is the Unix domain socket path. Required.
	Socket string
	// ScratchDir is the directory created and cleaned for each EnvGate run.
	// Empty defaults to $TMPDIR/factory-gate-<uid>.
	ScratchDir string
	// Log records lifecycle events. Nil discards.
	Log *slog.Logger

	sem chan struct{}

	activeMu   sync.Mutex
	activePGID int
}

// Serve listens on s.Socket and handles connections until ctx is canceled.
// On cancellation, it stops accepting, kills any active process group, waits
// for in-flight handlers, and removes the socket file.
func (s *Server) Serve(ctx context.Context) error {
	if s.Socket == "" {
		return errors.New("sessionexec: socket path is required")
	}
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	s.sem = make(chan struct{}, 1)

	if err := os.MkdirAll(filepath.Dir(s.Socket), 0o770); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	_ = os.Remove(s.Socket)

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", s.Socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.Socket, err)
	}
	// Group-writable so the worker (uid 1000, gid 1000) can connect to the
	// session agent (uid 1001, gid 1000).
	if err := os.Chmod(s.Socket, 0o660); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.Socket)
		return fmt.Errorf("chmod socket %s: %w", s.Socket, err)
	}
	defer func() { _ = os.Remove(s.Socket) }()

	s.Log.Info("session agent listening", "socket", s.Socket)

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		s.killActive()
	}()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			s.Log.Warn("accept failed", "err", err)
			continue
		}
		wg.Go(func() {
			defer conn.Close()
			s.handle(ctx, conn)
		})
	}
	wg.Wait()
	return nil
}

func (s *Server) setActive(pgid int) {
	s.activeMu.Lock()
	s.activePGID = pgid
	s.activeMu.Unlock()
}

func (s *Server) killActive() {
	s.activeMu.Lock()
	pgid := s.activePGID
	s.activeMu.Unlock()
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func (s *Server) scratchPath() string {
	if s.ScratchDir != "" {
		return s.ScratchDir
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("factory-gate-%d", os.Getuid()))
}

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	dec := json.NewDecoder(conn)
	var req request
	if err := dec.Decode(&req); err != nil {
		return
	}
	w := &frameWriter{conn: conn}
	switch req.Op {
	case opPing:
		_ = w.send(event{Type: eventPong})
	case opExec:
		s.handleExec(ctx, conn, dec, w, req)
	default:
		_ = w.send(event{Type: eventExit, Code: -1, Error: fmt.Sprintf("unknown op %q", req.Op)})
	}
}

func (s *Server) handleExec(ctx context.Context, conn net.Conn, dec *json.Decoder, w *frameWriter, req request) {
	// Serialize commands one at a time while remaining responsive to shutdown.
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		_ = w.send(event{Type: eventExit, Code: -1, Error: "session agent shutting down"})
		return
	}

	if len(req.Argv) == 0 {
		_ = w.send(event{Type: eventExit, Code: -1, Error: "empty argv"})
		return
	}
	bin, err := exec.LookPath(req.Argv[0])
	if err != nil {
		_ = w.send(event{Type: eventExit, Code: -1, NotFound: true, Error: err.Error()})
		return
	}

	var env []string
	switch req.EnvMode {
	case EnvHarness:
		env = HarnessEnv(os.Environ())
		if len(req.ExtraEnv) > 0 {
			env = WithEnv(env, req.ExtraEnv...)
		}
	case EnvGate, EnvPreview:
		scratch := s.scratchPath()
		if err := RemoveTree(scratch); err != nil {
			_ = w.send(event{Type: eventExit, Code: -1, Error: fmt.Sprintf("clear gate scratch directory: %v", err)})
			return
		}
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			_ = w.send(event{Type: eventExit, Code: -1, Error: fmt.Sprintf("create gate scratch directory: %v", err)})
			return
		}
		defer func() { _ = RemoveTree(scratch) }()
		if req.EnvMode == EnvPreview {
			env = PreviewEnv(os.Environ(), scratch, req.ExtraEnv)
		} else {
			env = GateEnv(os.Environ(), scratch)
		}
	default:
		_ = w.send(event{Type: eventExit, Code: -1, Error: fmt.Sprintf("invalid env_mode %q", req.EnvMode)})
		return
	}

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, bin, req.Argv[1:]...)
	cmd.Dir = req.Dir
	cmd.Env = env
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	cmd.Stdout = &streamWriter{kind: eventStdout, w: w}
	cmd.Stderr = &streamWriter{kind: eventStderr, w: w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = waitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	if err := cmd.Start(); err != nil {
		_ = w.send(event{Type: eventExit, Code: -1, Error: err.Error()})
		return
	}

	pid := cmd.Process.Pid
	s.setActive(pid)
	var exited atomic.Bool

	// Watch the client connection for an explicit cancel frame or EOF (client died).
	go func() {
		for {
			var ctrl controlMsg
			err := dec.Decode(&ctrl)
			if exited.Load() {
				return
			}
			if err != nil || ctrl.Type == msgCancel {
				cancel()
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	exited.Store(true)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	s.setActive(0)

	if req.Dir != "" {
		makeGroupAccessible(req.Dir)
	}

	ev := event{Type: eventExit}
	switch {
	case waitErr == nil:
	case errors.Is(waitErr, exec.ErrWaitDelay):
		ev.WaitDelay = true
	default:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			ev.Code = exitErr.ExitCode()
		} else {
			ev.Code = -1
			ev.Error = waitErr.Error()
		}
	}
	_ = w.sendFinal(ev)
	_ = conn.Close()
}

// makeGroupAccessible walks dir without following symlinks, skipping .git, and
// ensures every regular file and directory owned by this process is accessible
// to its group (uid 1000 in gid 1000) so the worker can read, stage, and delete
// anything a session or gate created.
func makeGroupAccessible(dir string) {
	uid := os.Getuid()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() && p != dir && d.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != uid {
			return nil
		}
		mode := info.Mode()
		switch {
		case d.IsDir():
			want := (mode & (fs.ModePerm | fs.ModeSetgid)) | 0o070
			if want != mode&(fs.ModePerm|fs.ModeSetgid) {
				_ = os.Chmod(p, want)
			}
		case d.Type().IsRegular():
			add := fs.FileMode(0o060)
			if mode&0o100 != 0 {
				add |= 0o010
			}
			want := (mode & fs.ModePerm) | add
			if want != mode&fs.ModePerm {
				_ = os.Chmod(p, want)
			}
		}
		return nil
	})
}

type frameWriter struct {
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

func (f *frameWriter) send(ev event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	return f.writeLocked(ev)
}

func (f *frameWriter) sendFinal(ev event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	f.closed = true
	return f.writeLocked(ev)
}

func (f *frameWriter) writeLocked(ev event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = f.conn.Write(data)
	return err
}

type streamWriter struct {
	kind string
	w    *frameWriter
}

func (s *streamWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		n := min(len(p), streamChunkBytes)
		chunk := p[:n]
		p = p[n:]
		if err := s.w.send(event{Type: s.kind, Data: chunk}); err != nil {
			return total - len(p) - n, err
		}
	}
	return total, nil
}
