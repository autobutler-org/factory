// Package dora computes the factory's delivery metrics (#23) for one
// repository and time window: deployment frequency, lead time for changes
// and its segments, change failure rate, failed deployment recovery time,
// rework rate, and flow from request to production. docs/dora.md defines
// each one.
//
// It holds all of the arithmetic and none of the storage: Compute takes
// plain rows (items, outputs, deployments, failures) that the caller read,
// and returns a Report. It has no SQL, no HTTP and no clock, so a past
// window computes the same from the same rows every time. Deciding which
// outputs a deployment shipped and which deployment resolves a failure is
// the store's job (internal/work); Compute reads the result.
package dora

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Group-by values Compute takes.
const (
	ByClaimantKind = "claimant_kind"
	BySource       = "source"
	ByWeek         = "week"
)

// None is the group of an item never claimed, or of one with no source.
const None = "none"

// The lead time segments, in order.
const (
	SegmentDesign  = "design"
	SegmentQueue   = "queue"
	SegmentBuild   = "build"
	SegmentReview  = "review"
	SegmentRelease = "release"
)

// Segments lists the lead time segments in order.
func Segments() []string {
	return []string{SegmentDesign, SegmentQueue, SegmentBuild, SegmentReview, SegmentRelease}
}

// Where lead time ends: at the production deployment, or at the merge when
// the repository has no deployment signal.
const (
	EndDeployed = "deployed"
	EndMerged   = "merged"
)

// ErrInvalid is returned for a window or group-by Compute cannot use.
var ErrInvalid = errors.New("invalid metrics request")

// Item is a work item that names the repository.
type Item struct {
	ID     string
	Source string
	// ClaimantKind is who took the item from ready: cluster or local;
	// empty when it was never taken.
	ClaimantKind string
	// Fix is true for an item of kind fix that names the output it repairs:
	// unplanned work caused by something the factory shipped.
	Fix       bool
	CreatedAt time.Time
	// ReadyAt is when the item first became ready, ClaimedAt when it first
	// left ready for in_progress. Nil when it never did.
	ReadyAt   *time.Time
	ClaimedAt *time.Time
}

// Output is a pull request or commit an item produced in the repository.
type Output struct {
	ID     int64
	ItemID string
	// FirstCommitAt starts lead time; OpenedAt is when the output was
	// recorded (a pull request opened).
	FirstCommitAt time.Time
	OpenedAt      time.Time
	// MergedAt is nil until the output merged.
	MergedAt *time.Time
	// DeploymentID and DeployedAt name the first successful production
	// deployment that shipped the output; nil until one did.
	DeploymentID *int64
	DeployedAt   *time.Time
}

// Deployment is a production deployment of the repository.
type Deployment struct {
	ID         int64
	Success    bool
	FinishedAt time.Time
}

// Failure is a change failure recorded against the repository.
type Failure struct {
	ID int64
	// DeploymentID is the deployment blamed; nil when none is known.
	DeploymentID *int64
	DetectedAt   time.Time
	// ResolvedAt is nil while the failure is open.
	ResolvedAt *time.Time
}

// Input is everything Compute reads for one repository.
type Input struct {
	Repo     string
	From, To time.Time
	// GroupBy is empty, ByClaimantKind, BySource or ByWeek.
	GroupBy     string
	Items       []Item
	Outputs     []Output
	Deployments []Deployment
	Failures    []Failure
	// DeploymentSignal is true once the repository has any deployment
	// recorded, in any window. Without it the deployment-based metrics are
	// unavailable rather than zero, and lead time stops at the merge.
	DeploymentSignal bool
}

// Quantiles summarizes durations in seconds: how many, the median and the
// 90th percentile, by the nearest-rank method.
type Quantiles struct {
	Count  int     `json:"count"`
	Median float64 `json:"median"`
	P90    float64 `json:"p90"`
}

// Metrics are the figures for one group. A nil figure is unavailable: it
// needs a deployment signal, or it has nothing to divide by.
type Metrics struct {
	// Group is the group's value: a claimant kind, a source, or the Monday
	// (UTC) a week starts on as 2006-01-02. Empty for the total.
	Group string `json:"group,omitempty"`
	// Deployments counts successful production deployments in the window;
	// DeploymentFrequency is that per day.
	Deployments         int      `json:"deployments"`
	DeploymentFrequency *float64 `json:"deployment_frequency"`
	// LeadTime runs from an output's first commit to LeadTimeEnd, over the
	// outputs that reached it in the window. Segments break it down.
	LeadTime    *Quantiles            `json:"lead_time"`
	LeadTimeEnd string                `json:"lead_time_end"`
	Segments    map[string]*Quantiles `json:"segments"`
	// Flow runs from ready to LeadTimeEnd.
	Flow *Quantiles `json:"flow"`
	// ChangeFailureRate is the share of production deployments (successful
	// or failed) finished in the window that a failure blames.
	ChangeFailureRate *float64 `json:"change_failure_rate"`
	// RecoveryTime runs from detection to resolution, over the failures
	// resolved in the window; OpenFailures counts those still open at its
	// end.
	RecoveryTime *Quantiles `json:"recovery_time"`
	OpenFailures int        `json:"open_failures"`
	// ReworkRate is the share of items created in the window that are fixes
	// for something the factory shipped.
	ReworkRate *float64 `json:"rework_rate"`
	// Items are the IDs of the work items behind the figures, so an outlier
	// can be opened.
	Items []string `json:"items"`
}

// Report is the result of Compute.
type Report struct {
	Repo    string    `json:"repo"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	GroupBy string    `json:"group_by,omitempty"`
	// Total is the whole window, every change included.
	Total Metrics `json:"total"`
	// Groups split it by GroupBy, in order; none without one.
	Groups []Metrics `json:"groups"`
	// Missing says what cannot be computed and how to enable it.
	Missing []string `json:"missing"`
}

// Compute returns the metrics of in.Repo over [in.From, in.To). Times may be
// in any zone; weeks are bucketed in UTC.
func Compute(in Input) (Report, error) {
	if !in.To.After(in.From) {
		return Report{}, fmt.Errorf("%w: the window must end after it starts (from %s, to %s)", ErrInvalid, in.From.Format(time.RFC3339), in.To.Format(time.RFC3339))
	}
	if !slices.Contains([]string{"", ByClaimantKind, BySource, ByWeek}, in.GroupBy) {
		return Report{}, fmt.Errorf("%w: group_by must be %s, %s or %s, not %q", ErrInvalid, ByClaimantKind, BySource, ByWeek, in.GroupBy)
	}
	r := Report{Repo: in.Repo, From: in.From.UTC(), To: in.To.UTC(), GroupBy: in.GroupBy, Groups: []Metrics{}, Missing: []string{}}
	if !in.DeploymentSignal {
		r.Missing = append(r.Missing, "no production deployment of "+in.Repo+" has been recorded, so lead time stops at the merge and "+
			"the release segment, deployment frequency, change failure rate and recovery time are unavailable. "+
			"Wire the repository's deployments in: docs/dora.md#wiring-in-deployments")
	}
	r.Total = compute(in, in.From, in.To, func(Item) bool { return true }, true)
	switch in.GroupBy {
	case ByWeek:
		for start := weekStart(in.From); start.Before(in.To); start = start.AddDate(0, 0, 7) {
			from, to := maxTime(start, in.From), minTime(start.AddDate(0, 0, 7), in.To)
			m := compute(in, from, to, func(Item) bool { return true }, true)
			m.Group = start.Format(time.DateOnly)
			r.Groups = append(r.Groups, m)
		}
	case ByClaimantKind, BySource:
		key := func(i Item) string { return orNone(i.ClaimantKind) }
		if in.GroupBy == BySource {
			key = func(i Item) string { return orNone(i.Source) }
		}
		var groups []string
		for _, i := range in.Items {
			if k := key(i); !slices.Contains(groups, k) {
				groups = append(groups, k)
			}
		}
		slices.Sort(groups)
		for _, g := range groups {
			m := compute(in, in.From, in.To, func(i Item) bool { return key(i) == g }, false)
			m.Group = g
			r.Groups = append(r.Groups, m)
		}
	}
	return r, nil
}

// compute returns the metrics over [from, to) of the items keep takes. A
// deployment counts when it shipped one of their outputs, or, with all set,
// always.
func compute(in Input, from, to time.Time, keep func(Item) bool, all bool) Metrics {
	within := func(t time.Time) bool { return !t.Before(from) && t.Before(to) }
	items := map[string]Item{}
	for _, i := range in.Items {
		if keep(i) {
			items[i.ID] = i
		}
	}
	m := Metrics{LeadTimeEnd: EndMerged, Segments: map[string]*Quantiles{}, Items: []string{}}
	behind := map[string]bool{}

	// Lead time, its segments, and flow, over the outputs that reached
	// production (or merged, with no signal) in the window.
	shipped := map[int64]bool{} // deployments that shipped a kept output
	var lead, flow []float64
	seg := map[string][]float64{}
	for _, o := range in.Outputs {
		item, ok := items[o.ItemID]
		if !ok {
			continue
		}
		if o.DeploymentID != nil {
			shipped[*o.DeploymentID] = true
		}
		end := o.MergedAt
		if in.DeploymentSignal {
			end = o.DeployedAt
		}
		if end == nil || !within(*end) {
			continue
		}
		behind[item.ID] = true
		lead = append(lead, seconds(o.FirstCommitAt, *end))
		if item.ReadyAt != nil {
			flow = append(flow, seconds(*item.ReadyAt, *end))
		}
		add := func(name string, a, b *time.Time) {
			if a != nil && b != nil {
				seg[name] = append(seg[name], seconds(*a, *b))
			}
		}
		created, opened := item.CreatedAt, o.OpenedAt
		add(SegmentDesign, &created, item.ReadyAt)
		add(SegmentQueue, item.ReadyAt, item.ClaimedAt)
		add(SegmentBuild, item.ClaimedAt, &opened)
		add(SegmentReview, &opened, o.MergedAt)
		if in.DeploymentSignal {
			add(SegmentRelease, o.MergedAt, o.DeployedAt)
		}
	}
	m.LeadTime, m.Flow = quantiles(lead), quantiles(flow)
	for _, name := range Segments() {
		m.Segments[name] = quantiles(seg[name])
	}

	// Rework: fixes among the items created in the window.
	var created, fixes int
	for _, i := range items {
		if within(i.CreatedAt) {
			created++
			if i.Fix {
				fixes++
				behind[i.ID] = true
			}
		}
	}
	m.ReworkRate = ratio(fixes, created)

	if in.DeploymentSignal {
		m.LeadTimeEnd = EndDeployed
		blamed := map[int64]bool{}
		for _, f := range in.Failures {
			if f.DeploymentID != nil {
				blamed[*f.DeploymentID] = true
			}
		}
		counted := map[int64]bool{}
		var finished, failed int
		for _, d := range in.Deployments {
			if !within(d.FinishedAt) || (!all && !shipped[d.ID]) {
				continue
			}
			counted[d.ID] = true
			finished++
			if d.Success {
				m.Deployments++
			}
			if blamed[d.ID] {
				failed++
			}
		}
		days := to.Sub(from).Hours() / 24
		freq := float64(m.Deployments) / days
		m.DeploymentFrequency = &freq
		m.ChangeFailureRate = ratio(failed, finished)
		var recovery []float64
		for _, f := range in.Failures {
			// A group takes the failures that blame one of its deployments;
			// the total takes every failure.
			if !all && (f.DeploymentID == nil || !shipped[*f.DeploymentID]) {
				continue
			}
			switch {
			case f.ResolvedAt != nil && within(*f.ResolvedAt):
				recovery = append(recovery, seconds(f.DetectedAt, *f.ResolvedAt))
			case f.DetectedAt.Before(to) && (f.ResolvedAt == nil || !f.ResolvedAt.Before(to)):
				m.OpenFailures++
			}
		}
		m.RecoveryTime = quantiles(recovery)
	}
	for id := range behind {
		m.Items = append(m.Items, id)
	}
	slices.Sort(m.Items)
	return m
}

// quantiles returns the count, median and 90th percentile of xs by nearest
// rank, or nil for none.
func quantiles(xs []float64) *Quantiles {
	if len(xs) == 0 {
		return nil
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	rank := func(p float64) float64 { return s[int(math.Ceil(p*float64(len(s))))-1] }
	return &Quantiles{Count: len(s), Median: rank(0.5), P90: rank(0.9)}
}

func ratio(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	r := float64(n) / float64(d)
	return &r
}

func seconds(from, to time.Time) float64 { return to.Sub(from).Seconds() }

// weekStart is the Monday 00:00 UTC on or before t.
func weekStart(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

func orNone(s string) string {
	if s == "" {
		return None
	}
	return s
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
