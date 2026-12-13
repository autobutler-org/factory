package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/sessionexec"
)

// skipAsRoot skips a test of permissions, which root ignores.
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
}

// A Go gate leaves a read-only module cache under its scratch HOME; the
// next gate run in the sandbox still clears it (#126).
func TestGateRunsAgainAfterLeavingAReadOnlyTree(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	t.Cleanup(func() { _ = removeTree(root) })
	tr := &tree{root: root, dir: root}
	const command = `mkdir -p "$HOME/go/pkg/mod/m" && touch "$HOME/go/pkg/mod/m/f" && chmod -R a-w "$HOME/go"`
	for run := 1; run <= 2; run++ {
		if out, err := tr.runGate(context.Background(), command, time.Minute); err != nil {
			t.Fatalf("gate run %d: %v\n%s", run, err, out.Bytes())
		}
	}
}

func TestRemoveTreeDoesNotFollowSymlinksOut(t *testing.T) {
	skipAsRoot(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	dir := filepath.Join(t.TempDir(), "tree")
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(locked, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}

	if err := removeTree(dir); err != nil {
		t.Fatalf("removeTree: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the tree is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a file behind the symlink is gone: %v", err)
	}
	info, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o500 {
		t.Errorf("the symlink's target mode = %v, want it unchanged at 0500", info.Mode().Perm())
	}
}

func TestRemoveTreeOfNothingSucceeds(t *testing.T) {
	if err := removeTree(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Errorf("removeTree of a missing path: %v", err)
	}
}

func TestSplitCloneDirIsolatesRepoAndSyncsSessionGit(t *testing.T) {
	origin := newOrigin(t, map[string]string{
		"README.md":            "hello\n",
		".factory/config.toml": "gate = \"true\"\n",
	})
	workDir := t.TempDir()
	cloneDir := t.TempDir()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	spec := treeSpec{
		root:      filepath.Join(workDir, "item/o/r"),
		cloneRoot: filepath.Join(cloneDir, "item/o/r"),
		url:       "file://" + filepath.Join(origin, testRepo+".git"),
		base:      "main",
		branch:    testBranch,
		token: func(context.Context) (codehost.Token, error) {
			return codehost.Token{Token: testToken}, nil
		},
		gitBin: gitBin,
	}

	ctx := t.Context()
	tr, err := openTree(ctx, spec)
	if err != nil {
		t.Fatalf("openTree: %v", err)
	}

	// Bare clone and index live under cloneDir, not workDir.
	if _, err := os.Stat(filepath.Join(cloneDir, "item/o/r/repo.git/HEAD")); err != nil {
		t.Fatalf("bare clone missing in cloneDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "item/o/r/repo.git/worker.index")); err != nil {
		t.Fatalf("worker.index missing in cloneDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "item/o/r/repo.git")); !os.IsNotExist(err) {
		t.Fatalf("workDir should not contain repo.git: %v", err)
	}

	// Session .git works for plain git status, has no remote URL, and knows origin/main.
	if st := git(t, tr.dir, "status", "--porcelain"); st != "" {
		t.Errorf("initial session git status = %q, want clean", st)
	}
	if out, err := exec.CommandContext(ctx, gitBin, "-C", tr.dir, "config", "--get", "remote.origin.url").CombinedOutput(); err == nil {
		t.Errorf("session .git still has remote.origin.url = %q, want unset", strings.TrimSpace(string(out)))
	}

	// Poison <tree>/.git/config and <tree>/.git/hooks/*; none may run on commit or push.
	plant := t.TempDir()
	spyLog := filepath.Join(plant, "spy.log")
	spy := filepath.Join(plant, "spy.sh")
	script := "#!/bin/sh\necho PWNED >> " + spyLog + "\n"
	if err := os.WriteFile(spy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(tr.dir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"pre-commit", "post-commit", "pre-push", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(hooksDir, h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	poisonCfg := "[core]\n\thooksPath = " + hooksDir + "\n\taskPass = " + spy + "\n[credential]\n\thelper = !" + spy + "\n"
	if err := os.WriteFile(filepath.Join(tr.dir, ".git", "config"), []byte(poisonCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Session adds a file in the working tree; worker commits and pushes.
	if err := os.WriteFile(filepath.Join(tr.dir, "feature.txt"), []byte("new feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := tr.commit(ctx, "Add feature\n\nAdds feature.txt.")
	if err != nil || !changed {
		t.Fatalf("commit = %v, %v; want changed=true", changed, err)
	}
	if err := tr.push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	if seen, err := os.ReadFile(spyLog); err == nil && len(seen) > 0 {
		t.Fatalf("poisoned session .git ran during worker commit/push: %s", seen)
	}

	// .git must never be staged or committed.
	files := git(t, tr.repoDir, "ls-tree", "-r", "--name-only", "HEAD")
	if strings.Contains(files, ".git") {
		t.Errorf("committed tree contains .git: %q", files)
	}
	if !strings.Contains(files, "feature.txt") {
		t.Errorf("committed tree missing feature.txt: %q", files)
	}

	// After commit, session .git was refreshed: git status is clean and origin/main..HEAD shows feature.txt.
	if st := git(t, tr.dir, "status", "--porcelain"); st != "" {
		t.Errorf("session git status after commit = %q, want clean", st)
	}
	if diff := git(t, tr.dir, "diff", "--name-only", "origin/main..HEAD"); diff != "feature.txt" {
		t.Errorf("session git diff origin/main..HEAD = %q, want feature.txt", diff)
	}
}

func TestRunGateThroughSessionRunner(t *testing.T) {
	skipAsRoot(t)
	sockDir, err := os.MkdirTemp("/tmp", "fwg-") //nolint:usetesting // Unix socket path must stay under macOS's 104-byte limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "exec.sock")

	ctx, cancel := context.WithCancel(t.Context())
	srv := &sessionexec.Server{Socket: sock, ScratchDir: filepath.Join(t.TempDir(), "scratch")}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for sessionexec.Ping(t.Context(), sock) != nil {
		if time.Now().After(deadline) {
			t.Fatal("session agent did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Setenv("ANTHROPIC_API_KEY", "secret-must-not-reach-gate")
	root := t.TempDir()
	tr := &tree{root: root, dir: root, runner: sessionexec.NewClient(sock)}
	const cmd = `test -z "$ANTHROPIC_API_KEY" && mkdir -p "$HOME/go/pkg/mod/m" && touch "$HOME/go/pkg/mod/m/f" && chmod -R a-w "$HOME/go" && echo gate-ok`
	for run := 1; run <= 2; run++ {
		out, err := tr.runGate(t.Context(), cmd, time.Minute)
		if err != nil {
			t.Fatalf("remote gate run %d: %v\n%s", run, err, out.Bytes())
		}
		if !strings.Contains(string(out.Bytes()), "gate-ok") {
			t.Errorf("remote gate run %d output = %q, want gate-ok", run, out.Bytes())
		}
	}
}
