package sessionexec

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tempSocket(t *testing.T) string {
	t.Helper()
	// Short path under /tmp so macOS's 104-byte Unix socket limit is never hit.
	dir, err := os.MkdirTemp("/tmp", "fse-") //nolint:usetesting // Unix socket path must stay under macOS's 104-byte limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "exec.sock")
}

func startTestServer(t *testing.T) (*Client, string) {
	t.Helper()
	sock := tempSocket(t)
	ctx, cancel := context.WithCancel(t.Context())
	srv := &Server{Socket: sock, ScratchDir: filepath.Join(t.TempDir(), "scratch")}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Server.Serve: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := Ping(t.Context(), sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session agent at %s did not become ready", sock)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return NewClient(sock), sock
}

func TestPingAndSocketMode(t *testing.T) {
	_, sock := startTestServer(t)
	if err := Ping(t.Context(), sock); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o660 {
		t.Errorf("socket mode = %04o, want 0660", perm)
	}
}

func TestClientStreamsStdoutStderrAndStdin(t *testing.T) {
	client, _ := startTestServer(t)
	var stdout, stderr bytes.Buffer
	err := client.Run(t.Context(), Spec{
		Argv:    []string{"sh", "-c", `read line; echo "out:$line"; echo "err:$line" >&2`},
		Dir:     t.TempDir(),
		EnvMode: EnvHarness,
		Stdin:   []byte("hello-world\n"),
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := stdout.String(); got != "out:hello-world\n" {
		t.Errorf("stdout = %q, want %q", got, "out:hello-world\n")
	}
	if got := stderr.String(); got != "err:hello-world\n" {
		t.Errorf("stderr = %q, want %q", got, "err:hello-world\n")
	}
}

func TestClientEnvHarnessAndGateIsolation(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "server-anthropic-key")
	t.Setenv("FACTORY_API_TOKEN", "should-never-leak")
	client, _ := startTestServer(t)

	// EnvHarness gets server's ANTHROPIC_*, applies ExtraEnv overrides, and drops FACTORY_*.
	var out bytes.Buffer
	err := client.Run(t.Context(), Spec{
		Argv:     []string{"sh", "-c", `printf "key=%s base=%s tok=%s" "$ANTHROPIC_API_KEY" "$ANTHROPIC_BASE_URL" "$FACTORY_API_TOKEN"`},
		Dir:      t.TempDir(),
		EnvMode:  EnvHarness,
		ExtraEnv: []string{"ANTHROPIC_BASE_URL=http://proxy.test", "ANTHROPIC_API_KEY=fmp_proxy"},
		Stdout:   &out,
	})
	if err != nil {
		t.Fatalf("EnvHarness Run: %v", err)
	}
	if want := "key=fmp_proxy base=http://proxy.test tok="; out.String() != want {
		t.Errorf("EnvHarness output = %q, want %q", out.String(), want)
	}

	// EnvGate drops ANTHROPIC_* AND ignores ExtraEnv AND cleans read-only scratch dirs (#126).
	for run := 1; run <= 2; run++ {
		out.Reset()
		err = client.Run(t.Context(), Spec{
			Argv: []string{"sh", "-c", `
				printf "key=%s base=%s tok=%s" "$ANTHROPIC_API_KEY" "$ANTHROPIC_BASE_URL" "$FACTORY_API_TOKEN"
				mkdir -p "$HOME/go/pkg/mod/m" && touch "$HOME/go/pkg/mod/m/f" && chmod -R a-w "$HOME/go"
			`},
			Dir:      t.TempDir(),
			EnvMode:  EnvGate,
			ExtraEnv: []string{"ANTHROPIC_API_KEY=must-not-reach-gate", "ANTHROPIC_BASE_URL=http://nope"},
			Stdout:   &out,
		})
		if err != nil {
			t.Fatalf("EnvGate run %d: %v", run, err)
		}
		if want := "key= base= tok="; out.String() != want {
			t.Errorf("EnvGate run %d output = %q, want %q", run, out.String(), want)
		}
	}
}

func TestEnvPreviewIsolationAndProcessGroupCancel(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "server-anthropic-key")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "server-claude-token")
	t.Setenv("XAI_API_KEY", "server-xai-key")
	t.Setenv("FACTORY_API_TOKEN", "should-never-leak")
	t.Setenv("PORT", "9999")
	t.Setenv("HOST", "127.0.0.1")

	client, _ := startTestServer(t)

	for _, tc := range []struct {
		name   string
		runner Runner
	}{
		{name: "remote", runner: client},
		{name: "local", runner: Local{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := tc.runner.Run(t.Context(), Spec{
				Argv: []string{"sh", "-c", `
					printf "port=%s host=%s key=%s claude=%s xai=%s tok=%s extra=%s" \
						"$PORT" "$HOST" "$ANTHROPIC_API_KEY" "$CLAUDE_CODE_OAUTH_TOKEN" "$XAI_API_KEY" "$FACTORY_API_TOKEN" "$OTHER_SECRET"
					mkdir -p "$HOME/cache" && touch "$HOME/cache/f" && chmod -R a-w "$HOME/cache"
				`},
				Dir:     t.TempDir(),
				EnvMode: EnvPreview,
				ExtraEnv: []string{
					"PORT=3000",
					"HOST=0.0.0.0",
					"ANTHROPIC_API_KEY=must-not-pass",
					"FACTORY_API_TOKEN=must-not-pass",
					"OTHER_SECRET=blocked",
				},
				Stdout: &out,
			})
			if err != nil {
				t.Fatalf("EnvPreview Run: %v", err)
			}
			if want := "port=3000 host=0.0.0.0 key= claude= xai= tok= extra="; out.String() != want {
				t.Errorf("EnvPreview output = %q, want %q", out.String(), want)
			}
		})
	}

	// Verify context cancellation kills the entire preview process group.
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- client.Run(ctx, Spec{
			Argv:     []string{"sh", "-c", "sleep 300 &\necho $! > child.tmp\nmv child.tmp child.pid\nwait\n"},
			Dir:      dir,
			EnvMode:  EnvPreview,
			ExtraEnv: []string{"PORT=3000", "HOST=0.0.0.0"},
		})
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "child.pid")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				pid = n
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("child.pid was never written")
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("EnvPreview Run after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("EnvPreview Run did not return after cancel")
	}

	goneDeadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(goneDeadline) {
			t.Fatalf("preview grandchild pid %d survived cancellation", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestClientNotFoundAndExitCode(t *testing.T) {
	client, _ := startTestServer(t)

	err := client.Run(t.Context(), Spec{
		Argv:    []string{"definitely-missing-binary-xyz-123"},
		EnvMode: EnvHarness,
	})
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("missing binary err = %v, want exec.ErrNotFound", err)
	}

	err = client.Run(t.Context(), Spec{
		Argv:    []string{"sh", "-c", "exit 7"},
		EnvMode: EnvHarness,
	})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 7 {
		t.Errorf("exit 7 err = %v, want *ExitError{Code: 7}", err)
	}
}

func TestClientCancelKillsProcessGroup(t *testing.T) {
	client, _ := startTestServer(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- client.Run(ctx, Spec{
			Argv:    []string{"sh", "-c", "sleep 300 &\necho $! > child.tmp\nmv child.tmp child.pid\nwait\n"},
			Dir:     dir,
			EnvMode: EnvHarness,
		})
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "child.pid")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				pid = n
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("child.pid was never written")
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	// Verify the grandchild process is gone.
	goneDeadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(goneDeadline) {
			t.Fatalf("grandchild pid %d survived cancellation", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestClientWaitDelayWithLingeringChild(t *testing.T) {
	client, _ := startTestServer(t)
	dir := t.TempDir()
	var out bytes.Buffer
	// Background sleep drops stdin and holds stdout open while the main shell exits 0.
	// WaitDelay (5s) returns exec.ErrWaitDelay and sweeps the process group.
	err := client.Run(t.Context(), Spec{
		Argv:    []string{"sh", "-c", "sleep 300 <&- &\necho $! > child.pid\necho ok\n"},
		Dir:     dir,
		EnvMode: EnvHarness,
		Stdout:  &out,
	})
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Run with lingering child = %v, want exec.ErrWaitDelay", err)
	}
	if !strings.Contains(out.String(), "ok") {
		t.Errorf("stdout = %q, want ok", out.String())
	}
	b, readErr := os.ReadFile(filepath.Join(dir, "child.pid"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("lingering child %d survived WaitDelay sweep", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestMakeGroupAccessibleNormalizesFilesAndSkipsGitAndSymlinks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	client, _ := startTestServer(t)
	dir := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := client.Run(t.Context(), Spec{
		Argv: []string{"sh", "-c", `
			mkdir -p sub .git/objects
			echo hi > sub/file.txt
			chmod 0600 sub/file.txt
			echo bin > sub/run.sh
			chmod 0700 sub/run.sh
			echo gitobj > .git/objects/obj
			chmod 0600 .git/objects/obj
			ln -s "$1" sub/escape
			chmod 0500 sub
		`, "sh", outsideFile},
		Dir:     dir,
		EnvMode: EnvHarness,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { _ = RemoveTree(dir) })

	subInfo, err := os.Stat(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if subInfo.Mode().Perm()&0o070 != 0o070 {
		t.Errorf("sub perm = %04o, want group rwx", subInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(dir, "sub", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm()&0o060 != 0o060 || fileInfo.Mode().Perm()&0o110 != 0 {
		t.Errorf("file.txt perm = %04o, want group rw and no exec", fileInfo.Mode().Perm())
	}
	runInfo, err := os.Stat(filepath.Join(dir, "sub", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if runInfo.Mode().Perm()&0o070 != 0o070 {
		t.Errorf("run.sh perm = %04o, want group rwx", runInfo.Mode().Perm())
	}
	gitInfo, err := os.Stat(filepath.Join(dir, ".git", "objects", "obj"))
	if err != nil {
		t.Fatal(err)
	}
	if gitInfo.Mode().Perm() != 0o600 {
		t.Errorf(".git/objects/obj perm = %04o, want untouched 0600", gitInfo.Mode().Perm())
	}
	outInfo, err := os.Stat(outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	if outInfo.Mode().Perm() != 0o600 {
		t.Errorf("outside symlink target perm = %04o, want untouched 0600", outInfo.Mode().Perm())
	}
	linkInfo, err := os.Lstat(filepath.Join(dir, "sub", "escape"))
	if err != nil || linkInfo.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("symlink was altered: %v, %v", linkInfo, err)
	}
}

func TestLocalRunner(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (Local{}).Run(t.Context(), Spec{
		Argv:    []string{"sh", "-c", `read s; echo "out:$s"; echo "err:$s" >&2`},
		Dir:     t.TempDir(),
		EnvMode: EnvHarness,
		Stdin:   []byte("local\n"),
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Local.Run: %v", err)
	}
	if stdout.String() != "out:local\n" || stderr.String() != "err:local\n" {
		t.Errorf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
