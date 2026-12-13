package launcher

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

func TestReconcilePreviewsLimits(t *testing.T) {
	tests := []struct {
		name       string
		sandboxes  []sandbox.Sandbox
		runnable   []string
		maxTotal   int
		maxPerRepo int
		want       []string
	}{
		{
			name:       "disabled when maxTotal is zero",
			runnable:   []string{"i1/o/a/preview"},
			maxTotal:   0,
			maxPerRepo: 2,
			want:       nil,
		},
		{
			name: "caps per repo without starving other repos",
			runnable: []string{
				"i1/o/a/preview",
				"i2/o/a/preview",
				"i3/o/b/preview",
			},
			maxTotal:   2,
			maxPerRepo: 1,
			want:       []string{"i1/o/a/preview", "i3/o/b/preview"},
		},
		{
			name: "counts live previews against total and per-repo caps",
			sandboxes: []sandbox.Sandbox{
				{Name: "fw-1", Key: "i1/o/a/preview", Phase: sandbox.PhaseRunning},
				{Name: "fw-dead", Key: "i2/o/a/preview", Phase: sandbox.PhaseFailed},
			},
			runnable: []string{
				"i1/o/a/preview",
				"i2/o/a/preview",
				"i3/o/b/preview",
			},
			maxTotal:   2,
			maxPerRepo: 1,
			want:       []string{"i3/o/b/preview"},
		},
		{
			name: "unbounded per repo when maxPerRepo is zero",
			runnable: []string{
				"i1/o/a/preview",
				"i2/o/a/preview",
				"i3/o/a/preview",
			},
			maxTotal:   2,
			maxPerRepo: 0,
			want:       []string{"i1/o/a/preview", "i2/o/a/preview"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := reconcilePreviews(tt.sandboxes, tt.runnable, tt.maxTotal, tt.maxPerRepo)
			if !slices.Equal(got, tt.want) {
				t.Errorf("reconcilePreviews = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFormatPreviewComment(t *testing.T) {
	exp := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	ready := formatPreviewComment(db.ListPreviewsForCommentSyncRow{
		Repo:      "o/web",
		CommitSha: "abc1234",
		Port:      3000,
		Url:       "https://fw-1-o-web-preview-abcd.preview.example.com",
		State:     work.PreviewReady,
		ExpiresAt: exp,
	})
	for _, want := range []string{
		"<!-- factory: preview o/web -->",
		"**Preview:** ready - [https://fw-1-o-web-preview-abcd.preview.example.com](https://fw-1-o-web-preview-abcd.preview.example.com)",
		"`abc1234`",
		"2026-04-01T12:00:00Z",
	} {
		if !strings.Contains(ready, want) {
			t.Errorf("ready comment = %q, missing %q", ready, want)
		}
	}

	stopped := formatPreviewComment(db.ListPreviewsForCommentSyncRow{
		Repo:       "o/web",
		CommitSha:  "abc1234",
		State:      work.PreviewStopped,
		StopReason: "ttl_expired",
	})
	for _, want := range []string{
		"<!-- factory: preview o/web -->",
		"**Preview:** stopped (ttl_expired)",
		"`abc1234`",
		"- Reason: ttl_expired",
	} {
		if !strings.Contains(stopped, want) {
			t.Errorf("stopped comment = %q, missing %q", stopped, want)
		}
	}
}
