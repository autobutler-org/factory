package launcher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

func partitionSandboxes(sandboxes []sandbox.Sandbox) (normal, preview []sandbox.Sandbox) {
	for _, sb := range sandboxes {
		if sandbox.IsPreviewKey(sb.Key) {
			preview = append(preview, sb)
		} else {
			normal = append(normal, sb)
		}
	}
	return normal, preview
}

func partitionKeys(keys []string) (normal, preview []string) {
	for _, k := range keys {
		if sandbox.IsPreviewKey(k) {
			preview = append(preview, k)
		} else {
			normal = append(normal, k)
		}
	}
	return normal, preview
}

func previewRepo(key string) string {
	_, rest, ok := strings.Cut(key, "/")
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(rest, "/preview"))
}

// reconcilePreviews chooses which runnable preview chains to launch without
// exceeding maxTotal live preview sandboxes overall or maxPerRepo for any
// single repository (0 disables the per-repo cap; maxTotal <= 0 launches none).
func reconcilePreviews(sandboxes []sandbox.Sandbox, runnable []string, maxTotal, maxPerRepo int) []string {
	if maxTotal <= 0 {
		return nil
	}
	liveTotal := 0
	covered := map[string]bool{}
	liveByRepo := map[string]int{}
	for _, sb := range sandboxes {
		if !sb.Phase.Live() {
			continue
		}
		liveTotal++
		covered[sb.Key] = true
		if repo := previewRepo(sb.Key); repo != "" {
			liveByRepo[repo]++
		}
	}
	room := max(maxTotal-liveTotal, 0)
	if room == 0 {
		return nil
	}
	var start []string
	for _, k := range runnable {
		if len(start) == room {
			break
		}
		if covered[k] {
			continue
		}
		repo := previewRepo(k)
		if maxPerRepo > 0 && repo != "" && liveByRepo[repo] >= maxPerRepo {
			continue
		}
		covered[k] = true
		if repo != "" {
			liveByRepo[repo]++
		}
		start = append(start, k)
	}
	return start
}

// cleanupPreviewSandboxes immediately destroys any live preview sandbox whose
// preview step is no longer runnable/running or whose preview row has already
// ended (stopped, expired, failed, or restarted), returning the remaining
// preview sandboxes.
func (l *Launcher) cleanupPreviewSandboxes(ctx context.Context, sandboxes []sandbox.Sandbox, r *Report) ([]sandbox.Sandbox, error) {
	kept := make([]sandbox.Sandbox, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if !sb.Phase.Live() {
			kept = append(kept, sb)
			continue
		}
		ended, err := l.Work.EndObsoletePreviewSandbox(ctx, sb.Key, sb.Name, func(ctx context.Context) error {
			return l.Runtime.Destroy(ctx, sb.Name)
		})
		if err != nil {
			return nil, fmt.Errorf("stop preview sandbox %s: %w", sb.Name, err)
		}
		if ended {
			r.Stopped = append(r.Stopped, sb.Name)
			continue
		}
		kept = append(kept, sb)
	}
	return kept, nil
}

func previewCommentMarker(repo string) string {
	return fmt.Sprintf("<!-- factory: preview %s -->", repo)
}

func formatPreviewComment(row db.ListPreviewsForCommentSyncRow) string {
	var b strings.Builder
	b.WriteString(previewCommentMarker(row.Repo))
	b.WriteByte('\n')
	switch row.State {
	case work.PreviewReady:
		if row.Url != "" {
			fmt.Fprintf(&b, "**Preview:** ready - [%s](%s)\n", row.Url, row.Url)
		} else {
			fmt.Fprintf(&b, "**Preview:** ready (port %d)\n", row.Port)
		}
	case work.PreviewStarting:
		b.WriteString("**Preview:** starting\n")
	case work.PreviewFailed:
		b.WriteString("**Preview:** failed\n")
	default:
		if row.StopReason != "" {
			fmt.Fprintf(&b, "**Preview:** stopped (%s)\n", row.StopReason)
		} else {
			b.WriteString("**Preview:** stopped\n")
		}
	}
	var bullets []string
	if row.CommitSha != "" {
		bullets = append(bullets, fmt.Sprintf("- Commit: `%s`", row.CommitSha))
	}
	if row.State == work.PreviewStarting || row.State == work.PreviewReady {
		if !row.ExpiresAt.IsZero() {
			bullets = append(bullets, "- Expires: "+row.ExpiresAt.UTC().Format(time.RFC3339))
		}
	} else if row.StopReason != "" {
		bullets = append(bullets, "- Reason: "+row.StopReason)
	}
	if len(bullets) > 0 {
		b.WriteByte('\n')
		for _, line := range bullets {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// syncPreviewComments upserts one in-place pull request comment per
// (work_item_id, repo) whenever the preview's state, URL, commit, or reason
// changed since the last sync, persisting pr_comment_id on work_previews.
func (l *Launcher) syncPreviewComments(ctx context.Context) (int, error) {
	rows, err := l.Work.PreviewsForCommentSync(ctx)
	if err != nil {
		return 0, err
	}
	synced := 0
	for _, row := range rows {
		syncKey := row.WorkItemID + "/" + strings.ToLower(row.Repo)
		body := formatPreviewComment(row)

		l.commentMu.Lock()
		prev, seen := l.syncedComments[syncKey]
		l.commentMu.Unlock()
		if seen && prev == body {
			continue
		}

		prNum, err := codehost.PullNumber(row.PrUrl)
		if err != nil {
			l.Logger.Warn("could not parse pull request URL for preview comment", "work_item_id", row.WorkItemID, "url", row.PrUrl, "err", err)
			continue
		}
		host, err := l.Host(ctx, row.Repo)
		if err != nil {
			l.Logger.Warn("could not get code host for preview comment", "work_item_id", row.WorkItemID, "repo", row.Repo, "err", err)
			continue
		}
		commentID, err := codehost.UpsertComment(ctx, host, prNum, row.EffectiveCommentID, previewCommentMarker(row.Repo), body)
		if err != nil {
			l.Logger.Warn("could not sync preview comment", "work_item_id", row.WorkItemID, "repo", row.Repo, "url", row.PrUrl, "err", err)
			continue
		}
		if commentID > 0 && commentID != row.OwnCommentID {
			if err := l.Work.SetPreviewCommentID(ctx, row.ID, commentID); err != nil {
				return synced, fmt.Errorf("record preview comment id for %s: %w", row.ID, err)
			}
		}
		l.commentMu.Lock()
		if l.syncedComments == nil {
			l.syncedComments = map[string]string{}
		}
		l.syncedComments[syncKey] = body
		l.commentMu.Unlock()
		synced++
	}
	return synced, nil
}
