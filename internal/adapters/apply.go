package adapters

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/autobutler-org/factory/internal/work"
)

// Apply makes changes, in order, through svc, recorded as the adapter for
// source, and returns how the delivery ended: work.InboundApplied when any
// change did something, work.InboundIgnored when none did, and the reasons
// for each change that did nothing. A change the state machine refuses, or
// one about an item the factory does not track, is ignored rather than an
// error, so the sender does not retry it forever. err is set only for a
// failure worth retrying (the database), and stops at the change that hit it.
func Apply(ctx context.Context, svc *work.Service, source string, changes []Change) (result, reason string, err error) {
	actor := work.Actor{Kind: work.ActorAdapter, ID: source}
	var reasons []string
	applied := false
	for i, c := range changes {
		why, err := apply(ctx, svc, actor, source, c)
		switch {
		case err == nil && why == "":
			applied = true
		case err == nil:
			reasons = append(reasons, fmt.Sprintf("change %d (%s %s): %s", i+1, c.Kind, c.ExternalID, why))
		case ignorable(err):
			reasons = append(reasons, fmt.Sprintf("change %d (%s %s): %v", i+1, c.Kind, c.ExternalID, err))
		default:
			return "", "", fmt.Errorf("change %d (%s %s): %w", i+1, c.Kind, c.ExternalID, err)
		}
	}
	if len(changes) == 0 {
		reasons = append(reasons, "no changes: the adapter has nothing to do for this event")
	}
	result = work.InboundIgnored
	if applied {
		result = work.InboundApplied
	}
	return result, strings.Join(reasons, "; "), nil
}

// apply makes one change. It returns why when the change did nothing.
func apply(ctx context.Context, svc *work.Service, actor work.Actor, source string, c Change) (why string, err error) {
	switch c.Kind {
	case Upsert:
		res, err := svc.Upsert(ctx, work.NewItem{
			Source: source, ExternalID: c.ExternalID, ExternalURL: c.ExternalURL,
			Title: c.Title, Body: c.Body, Repos: c.Repos, State: c.State,
		}, actor)
		if err != nil || res.Changed {
			return "", err
		}
		return res.Reason, nil
	case Transition:
		item, err := svc.GetBySource(ctx, source, c.ExternalID)
		if c.ExternalID == "" {
			item, err = svc.PullItem(ctx, c.Pull.Repo, c.Pull.URL)
		}
		if err != nil {
			return "", err
		}
		if item.State == c.To {
			return "already " + c.To, nil
		}
		_, err = svc.Transition(ctx, item.ID, c.To, c.Reason, actor)
		return "", err
	case AddDependency, RemoveDependency:
		item, err := svc.GetBySource(ctx, source, c.ExternalID)
		if err != nil {
			return "", err
		}
		blocker, err := svc.GetBySource(ctx, source, c.BlockedBy)
		if err != nil {
			return "", err
		}
		if c.Kind == RemoveDependency {
			return "", svc.RemoveDependency(ctx, item.ID, blocker.ID, actor)
		}
		deps, err := svc.Dependencies(ctx, item.ID)
		if err != nil {
			return "", err
		}
		if slices.Contains(deps, blocker.ID) {
			return "already blocked by " + c.BlockedBy, nil
		}
		return "", svc.AddDependency(ctx, item.ID, blocker.ID, actor)
	case Output:
		return output(ctx, svc, actor, source, c)
	case Deployment:
		d := c.Deploy
		res, err := svc.RecordDeployment(ctx, work.DeploymentInput{
			Repo: d.Repo, Environment: d.Environment, SHA: d.SHA, Status: d.Status, StartedAt: d.StartedAt,
			FinishedAt: d.FinishedAt, Source: source, ExternalID: d.ExternalID, ExternalURL: d.URL,
		})
		if err != nil || res.Changed {
			return "", err
		}
		return res.Reason, nil
	case Revert:
		_, why, err := svc.RecordRevert(ctx, work.RevertInput{
			Repo: c.Pull.Repo, RevertedURL: c.Pull.URL, RevertURL: c.ExternalURL, At: c.At, Source: source,
		})
		return why, err
	case Ignore:
		return cmp.Or(c.Reason, "ignored"), nil
	}
	return "", fmt.Errorf("%w: unknown change kind %q", work.ErrInvalid, c.Kind)
}

// output reports a pull request. A merge or close of one an item recorded
// goes through work.Service.ObservePull, as the launcher's poller does, so
// the two agree and the second to see it changes nothing. An open one an
// item has not recorded is recorded on the item ExternalID names; its state
// then follows the output rules (in_review once its worker or claimant is
// done), not the webhook.
func output(ctx context.Context, svc *work.Service, actor work.Actor, source string, c Change) (string, error) {
	o := work.OutputInput{Repo: c.Pull.Repo, Kind: work.KindPullRequest, Branch: c.Pull.Branch, URL: c.Pull.URL, SHA: c.Pull.SHA, Status: c.Pull.Status, MergedAt: c.Pull.MergedAt}
	item, err := svc.PullItem(ctx, c.Pull.Repo, c.Pull.URL)
	switch {
	case err == nil && o.Status == work.OutputOpen:
		return "already recorded", nil
	case err == nil:
		changed, err := svc.ObservePull(ctx, item.ID, o, actor)
		if err != nil || changed {
			return "", err
		}
		return "already " + o.Status, nil
	case c.ExternalID == "":
		return "", err
	case o.Status != work.OutputOpen:
		return "pull request " + o.URL + " was not recorded while it was open", nil
	}
	if item, err = svc.GetBySource(ctx, source, c.ExternalID); err != nil {
		return "", err
	}
	_, err = svc.RecordOutput(ctx, item.ID, o, actor)
	return "", err
}

// ignorable reports whether err is the work service refusing a change, as
// opposed to failing to make it.
func ignorable(err error) bool {
	for _, refused := range []error{
		work.ErrInvalid, work.ErrNotFound, work.ErrIllegalTransition,
		work.ErrUnfinishedDependencies, work.ErrOutputsPending, work.ErrOutputConflict,
	} {
		if errors.Is(err, refused) {
			return true
		}
	}
	return false
}
