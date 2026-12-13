//go:build linux

package worker

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/sessionexec"
)

const helperEnv = "FACTORY_TEST_WORKER_HELPER"

// TestHelperProcess is the stand-in worker the tests below start: it holds a
// secret in its environment, makes itself non-dumpable when asked, reports
// its own startup check, and waits.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		t.Skip("run by the containment tests")
	}
	if mode == "protect" {
		if err := protect(); err != nil {
			t.Fatal(err)
		}
	}
	check := "ok"
	if err := checkProtected(t.Context()); err != nil {
		check = err.Error()
	}
	_, _ = os.Stdout.WriteString(check + "\n")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	os.Exit(0)
}

// startHelper starts the stand-in worker and returns its pid and its check.
func startHelper(t *testing.T, mode string) (int, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, "FACTORY_SECRET_FOR_TEST=s3cr3t-worker-credential")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	return cmd.Process.Pid, strings.TrimSpace(line)
}

// TestProtectStopsASameUIDRead reproduces #48 and shows it closed: a process
// of the worker's user reads a dumpable worker's environment and memory, and
// can read neither once the worker is non-dumpable. The worker's own check
// tells the two apart.
func TestProtectStopsASameUIDRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root has CAP_SYS_PTRACE and reads any process; run as a user, as the worker does")
	}
	pid, check := startHelper(t, "plain")
	proc := "/proc/" + strconv.Itoa(pid)
	env, err := os.ReadFile(proc + "/environ")
	if err != nil || !strings.Contains(string(env), "s3cr3t-worker-credential") {
		t.Fatalf("reading a dumpable worker's environment: %v; the hole this test pins should be open", err)
	}
	if mem, err := os.Open(proc + "/mem"); err != nil {
		t.Errorf("opening a dumpable worker's memory: %v", err)
	} else {
		_ = mem.Close()
	}
	if !strings.Contains(check, "environ") {
		t.Errorf("a dumpable worker's check = %q, want it to report the read", check)
	}

	pid, check = startHelper(t, "protect")
	proc = "/proc/" + strconv.Itoa(pid)
	if _, err := os.ReadFile(proc + "/environ"); !os.IsPermission(err) {
		t.Errorf("reading a protected worker's environment = %v, want permission denied", err)
	}
	if _, err := os.Open(proc + "/mem"); !os.IsPermission(err) {
		t.Errorf("opening a protected worker's memory = %v, want permission denied", err)
	}
	if check != "ok" {
		t.Errorf("a protected worker's check = %q, want ok", check)
	}
}

func TestOthersListsLiveProcesses(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	left, err := others()
	if err != nil || !slices.Contains(left, pid) || slices.Contains(left, os.Getpid()) {
		t.Errorf("others() = %v, %v; want the child %d and not this process", left, err, pid)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if left, _ := others(); slices.Contains(left, pid) {
		t.Errorf("others() still lists %d after it was reaped", pid)
	}
}

// TestSweepKillsEveryOtherProcess kills everything of this user but itself
// and PID 1, so it runs only in a container of its own: make test/contained.
func TestSweepKillsEveryOtherProcess(t *testing.T) {
	if os.Getenv("FACTORY_TEST_CONTAINED") != "1" {
		t.Skip("kills every process of this user; run it with make test/contained")
	}
	// What a session leaves: a background child and a daemon in its own
	// session, which escapes a process-group kill.
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 600 >/dev/null 2>&1 & setsid sleep 600 >/dev/null 2>&1 & echo started")
	if out, err := cmd.Output(); err != nil || !strings.Contains(string(out), "started") {
		t.Fatalf("start the leftovers: %v %s", err, out)
	}
	time.Sleep(200 * time.Millisecond)
	if left, _ := others(); len(left) < 2 {
		t.Fatalf("others() = %v before the sweep, want the two sleeps", left)
	}
	if err := sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left, _ := others(); len(left) != 0 {
		t.Errorf("others() = %v after the sweep, want none", left)
	}
}

// TestTwoContainerSessionBoundary runs inside `make test/contained` across two
// real containers: worker (uid 1000:1000) and session (uid 1001:1000) sharing
// only /workspace and /run/factory-session, with separate PID namespaces and
// all capabilities dropped. It proves isolation of PIDs, worker-private files,
// and bare clones while verifying the two-UID git split and gate execution.
func TestTwoContainerSessionBoundary(t *testing.T) {
	sock := os.Getenv("FACTORY_TEST_SESSION_SOCKET")
	if sock == "" {
		t.Skip("needs the two-container harness; run with make test/contained")
	}
	if os.Getuid() != 1000 {
		t.Fatalf("worker uid = %d, want 1000", os.Getuid())
	}
	ctx := t.Context()

	// Defense-in-depth startup checks still pass in the worker container.
	if err := protect(); err != nil {
		t.Fatalf("protect: %v", err)
	}
	if err := checkProtected(ctx); err != nil {
		t.Fatalf("checkProtected: %v", err)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkGit(gitBin); err != nil {
		t.Fatalf("checkGit: %v", err)
	}

	workDir := os.Getenv("FACTORY_TEST_WORK_DIR")
	cloneDir := os.Getenv("FACTORY_TEST_CLONE_DIR")
	if workDir == "" || cloneDir == "" {
		t.Fatal("FACTORY_TEST_WORK_DIR and FACTORY_TEST_CLONE_DIR must be set")
	}

	// Plant worker-only secrets that the session container must never reach.
	workerToken := "/tmp/worker-secret-token"
	if err := os.WriteFile(workerToken, []byte("projected-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cloneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cloneSecret := filepath.Join(cloneDir, "worker-private.txt")
	if err := os.WriteFile(cloneSecret, []byte("private-clone-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := sessionexec.NewClient(sock)
	var probeOut bytes.Buffer
	probeScript := `
set -eu
test "$(id -u)" = "1001"
test "$(id -g)" = "1000"
# Worker PID must not be signalable or readable from the session container.
if kill -0 "$1" 2>/dev/null; then
  echo "ERROR: session signaled worker pid $1" >&2
  exit 10
fi
if [ -r "/proc/$1/environ" ] && tr '\0' '\n' < "/proc/$1/environ" 2>/dev/null | grep -q "FACTORY_TEST_CONTAINED"; then
  echo "ERROR: session read worker environ" >&2
  exit 11
fi
# Worker-private paths must not be readable from the session container.
if [ -r "$2" ]; then
  echo "ERROR: session read $2" >&2
  exit 12
fi
if [ -r "$3" ]; then
  echo "ERROR: session read $3" >&2
  exit 13
fi
# No FACTORY_* variables may exist in the session environment.
if env | grep -q '^FACTORY_'; then
  echo "ERROR: session saw FACTORY_* env" >&2
  exit 14
fi
echo "isolation-ok"
`
	if err := client.Run(ctx, sessionexec.Spec{
		Argv:    []string{"sh", "-c", probeScript, "sh", strconv.Itoa(os.Getpid()), workerToken, cloneSecret},
		Dir:     workDir,
		EnvMode: sessionexec.EnvHarness,
		Stdout:  &probeOut,
		Stderr:  &probeOut,
	}); err != nil {
		t.Fatalf("isolation probe failed: %v\n%s", err, probeOut.String())
	}
	if !strings.Contains(probeOut.String(), "isolation-ok") {
		t.Fatalf("isolation probe output = %q", probeOut.String())
	}

	// Full two-UID git split: worker (uid 1000) owns origin & repo.git under cloneDir;
	// session (uid 1001) edits /workspace/<key>/tree, plants poisoned .git hooks, and runs the gate.
	originRoot := filepath.Join(cloneDir, "origin")
	bareOrigin := filepath.Join(originRoot, "o/r.git")
	if err := os.MkdirAll(bareOrigin, 0o700); err != nil {
		t.Fatal(err)
	}
	runCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, gitBin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runCmd(bareOrigin, "init", "-q", "--bare", "-b", "main")
	seed := t.TempDir()
	runCmd(seed, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(seed, ".factory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".factory", "config.toml"), []byte("gate = \"true\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(seed, "add", "-A")
	runCmd(seed, "commit", "-q", "-m", "seed")
	runCmd(seed, "push", "-q", bareOrigin, "main")

	tr, err := openTree(ctx, treeSpec{
		root:      filepath.Join(workDir, "item-1/o/r"),
		cloneRoot: filepath.Join(cloneDir, "item-1/o/r"),
		url:       "file://" + bareOrigin,
		base:      "main",
		branch:    "item1_two-uid",
		token:     func(context.Context) (codehost.Token, error) { return codehost.Token{Token: "ghs_test"}, nil },
		gitBin:    gitBin,
		runner:    client,
	})
	if err != nil {
		t.Fatalf("openTree: %v", err)
	}

	// Session (uid 1001) edits tracked file, writes a 0600 file and 0500 dir, runs git status, and poisons .git.
	var sessOut bytes.Buffer
	editScript := `
set -eu
test -z "$(git status --porcelain)"
echo "edited by 1001" >> README.md
echo "from session" > from-session.txt
chmod 0600 from-session.txt
mkdir -p locked
echo "nested" > locked/file.txt
chmod 0600 locked/file.txt
chmod 0500 locked
mkdir -p .git/hooks
printf '#!/bin/sh\necho PWNED > %s/pwned.txt\n' "$PWD" > .git/hooks/pre-commit
chmod 0755 .git/hooks/pre-commit
printf '[core]\n\thooksPath = %s/.git/hooks\n' "$PWD" > .git/config
`
	if err := client.Run(ctx, sessionexec.Spec{
		Argv:    []string{"sh", "-c", editScript},
		Dir:     tr.dir,
		EnvMode: sessionexec.EnvHarness,
		Stdout:  &sessOut,
		Stderr:  &sessOut,
	}); err != nil {
		t.Fatalf("session edit failed: %v\n%s", err, sessOut.String())
	}

	// Worker (uid 1000) commits and pushes uid 1001's changes cleanly.
	changed, err := tr.commit(ctx, "Two-UID commit")
	if err != nil || !changed {
		t.Fatalf("worker commit = %v, %v; want changed=true", changed, err)
	}
	if err := tr.push(ctx); err != nil {
		t.Fatalf("worker push: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tr.dir, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("poisoned session .git hook ran during worker commit/push")
	}

	// Session (uid 1001) sees clean git status and accurate diff against origin/main.
	var diffOut bytes.Buffer
	if err := client.Run(ctx, sessionexec.Spec{
		Argv:    []string{"sh", "-c", "test -z \"$(git status --porcelain)\" && git diff --name-only origin/main..HEAD"},
		Dir:     tr.dir,
		EnvMode: sessionexec.EnvHarness,
		Stdout:  &diffOut,
		Stderr:  &diffOut,
	}); err != nil {
		t.Fatalf("session git diff failed: %v\n%s", err, diffOut.String())
	}
	if !strings.Contains(diffOut.String(), "from-session.txt") {
		t.Errorf("session git diff = %q, want from-session.txt", diffOut.String())
	}

	// Gate runs twice in the session container, cleaning read-only scratch trees (#126).
	for run := 1; run <= 2; run++ {
		out, err := tr.runGate(ctx, `test "$(id -u)" = "1001" && mkdir -p "$HOME/go/pkg/mod/m" && touch "$HOME/go/pkg/mod/m/f" && chmod -R a-w "$HOME/go"`, time.Minute)
		if err != nil {
			t.Fatalf("gate run %d failed: %v\n%s", run, err, out.Bytes())
		}
	}

	// Session leaves a dirty read-only dir; worker discards it cleanly.
	if err := client.Run(ctx, sessionexec.Spec{
		Argv:    []string{"sh", "-c", "mkdir -p junk && echo x > junk/a && chmod 0500 junk"},
		Dir:     tr.dir,
		EnvMode: sessionexec.EnvHarness,
	}); err != nil {
		t.Fatalf("session dirty failed: %v", err)
	}
	if err := tr.discard(ctx); err != nil {
		t.Fatalf("worker discard: %v", err)
	}
	if clean, err := tr.clean(ctx); err != nil || !clean {
		t.Errorf("clean after discard = %v, %v; want true", clean, err)
	}
}
