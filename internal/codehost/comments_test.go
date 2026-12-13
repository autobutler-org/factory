package codehost

import (
	"errors"
	"slices"
	"testing"

	"github.com/autobutler-org/factory/internal/codehost/fakegh"
)

func TestUpsertComment(t *testing.T) {
	const marker = "<!-- factory: preview o/r -->"

	for _, tc := range []struct {
		name string
		host func(t *testing.T) (Host, func() []string)
	}{
		{
			name: "fake",
			host: func(t *testing.T) (Host, func() []string) {
				f := &Fake{Repo: testRepo}
				if _, err := f.OpenPull(t.Context(), "t", "b", "feat", "main"); err != nil {
					t.Fatal(err)
				}
				return f, func() []string { return f.Comments()[1] }
			},
		},
		{
			name: "github",
			host: func(t *testing.T) (Host, func() []string) {
				s, g := newGitHub(t)
				s.SeedPull(fakegh.Pull{Title: "t", Head: "feat", Base: "main"})
				return g, func() []string {
					_, comments := s.Snapshot()
					return comments[1]
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h, bodies := tc.host(t)

			// Seed an unrelated comment so marker matching must skip it.
			if err := h.Comment(ctx, 1, "unrelated review note"); err != nil {
				t.Fatal(err)
			}

			// First upsert with no ID and no existing marker creates a new comment.
			id, err := UpsertComment(ctx, h, 1, 0, marker, marker+"\nready v1")
			if err != nil {
				t.Fatalf("first UpsertComment: %v", err)
			}
			if id <= 0 {
				t.Fatalf("comment ID = %d, want > 0", id)
			}
			if got := bodies(); !slices.Equal(got, []string{"unrelated review note", marker + "\nready v1"}) {
				t.Fatalf("comments after create = %v", got)
			}

			// Second upsert with stored ID updates in place.
			id2, err := UpsertComment(ctx, h, 1, id, marker, marker+"\nready v2")
			if err != nil {
				t.Fatalf("second UpsertComment: %v", err)
			}
			if id2 != id {
				t.Errorf("id2 = %d, want %d", id2, id)
			}
			if got := bodies(); !slices.Equal(got, []string{"unrelated review note", marker + "\nready v2"}) {
				t.Fatalf("comments after update by ID = %v", got)
			}

			// Upsert with stale/deleted ID falls back to finding the marker in ListComments and updating it.
			id3, err := UpsertComment(ctx, h, 1, 99999, marker, marker+"\nstopped")
			if err != nil {
				t.Fatalf("third UpsertComment (stale ID): %v", err)
			}
			if id3 != id {
				t.Errorf("id3 = %d, want %d (found by marker)", id3, id)
			}
			if got := bodies(); !slices.Equal(got, []string{"unrelated review note", marker + "\nstopped"}) {
				t.Fatalf("comments after fallback by marker = %v", got)
			}

			// Direct UpdateComment on missing ID returns ErrCommentNotFound.
			if err := h.UpdateComment(ctx, 99999, "nope"); !errors.Is(err, ErrCommentNotFound) {
				t.Errorf("UpdateComment missing = %v, want ErrCommentNotFound", err)
			}
		})
	}
}
