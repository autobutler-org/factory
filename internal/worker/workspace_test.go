package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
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
