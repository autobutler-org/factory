package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/harness"
)

// TestClaudeWrapperUnderTheHarness drives the claude wrapper the development
// loops install through the real Claude Code harness.
func TestClaudeWrapperUnderTheHarness(t *testing.T) {
	bin := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(bin, "fakeagent"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	wrapper, err := os.ReadFile("claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), wrapper, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &harness.ClaudeCode{Bin: filepath.Join(bin, "claude")}
	if err := h.Check(ctx); err != nil {
		t.Fatalf("Check = %v, want logged in", err)
	}

	for _, tc := range []struct{ prompt, file, want string }{
		{"You are working on a factory work item, in a checkout", "hello.txt", "hello\n"},
		{"You are working on a factory work item, in a checkout", ".factory/pr.md", "Add hello\n"},
		{"You are reviewing the change for a pull request that is already open.", ".factory/review.md", "pass\n"},
		{"You are working on a factory work item, and the repository's gate command failed on its branch.", "fixed.txt", "fixed\n"},
	} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, ".factory"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := h.Run(ctx, harness.Request{Dir: dir, Prompt: tc.prompt}); err != nil {
			t.Fatalf("Run(%q) = %v", tc.prompt, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, tc.file)); err != nil || string(got) != tc.want {
			t.Errorf("after %q: %s = %q, %v; want %q", tc.prompt, tc.file, got, err, tc.want)
		}
	}
}
