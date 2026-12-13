package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The sessions write the text the worker commits and opens the pull request
// with, so each prompt that asks for such text forbids AI attribution in it.
func TestPromptsForbidAttribution(t *testing.T) {
	t.Parallel()
	item := Item{Title: "a title", Body: "a body"}
	for name, prompt := range map[string]string{
		"brief": brief(item, "owner/repo", "make check"),
	} {
		if !strings.Contains(prompt, "no AI attribution") {
			t.Errorf("%s prompt does not forbid AI attribution:\n%s", name, prompt)
		}
	}
}

func TestReadNoteRefusesSymlinkOutsideWorktree(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	secret := filepath.Join(outside, "token")
	if err := os.WriteFile(secret, []byte("top-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case 1: .factory/pr.md is a symlink pointing outside dir.
	dir1 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir1, ".factory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir1, ".factory", "pr.md")); err != nil {
		t.Fatal(err)
	}
	if text, ok := readNote(dir1, prTextPath); ok || text != "" {
		t.Errorf("readNote followed file symlink outside dir: ok=%v text=%q", ok, text)
	}
	dropNotes(dir1)
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("dropNotes removed target outside dir: %v", err)
	}

	// Case 2: .factory itself is a symlink pointing outside dir.
	dir2 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir2, ".factory")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "pr.md"), []byte("outside-pr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, ok := readNote(dir2, prTextPath); ok || text != "" {
		t.Errorf("readNote followed dir symlink outside dir: ok=%v text=%q", ok, text)
	}
	dropNotes(dir2)
	if _, err := os.Stat(filepath.Join(outside, "pr.md")); err != nil {
		t.Errorf("dropNotes followed dir symlink and removed outside file: %v", err)
	}
}
