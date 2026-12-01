package dora

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// t0 is a Monday, so a week window starts on it.
var t0 = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

func h(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }

func at(n float64) *time.Time { t := h(n); return &t }

func id(n int64) *int64 { return &n }

func hours(n float64) float64 { return n * 3600 }

func f(v float64) *float64 { return &v }

// item A: created at 0, ready at 1, claimed by the cluster at 3.
func itemA() Item {
	return Item{ID: "a", Source: "github", ClaimantKind: "cluster", CreatedAt: h(0), ReadyAt: at(1), ClaimedAt: at(3)}
}

// item B: created ready at 2, claimed locally at 4, no source.
func itemB() Item {
	return Item{ID: "b", ClaimantKind: "local", CreatedAt: h(2), ReadyAt: at(2), ClaimedAt: at(4)}
}

// output of A: first commit at 4, opened at 6, merged at 10.
func outA(dep *int64, deployed *time.Time) Output {
	return Output{ID: 1, ItemID: "a", FirstCommitAt: h(4), OpenedAt: h(6), MergedAt: at(10), DeploymentID: dep, DeployedAt: deployed}
}

// output of B: first commit at 5, opened at 7, merged at 12.
func outB(dep *int64, deployed *time.Time) Output {
	return Output{ID: 2, ItemID: "b", FirstCommitAt: h(5), OpenedAt: h(7), MergedAt: at(12), DeploymentID: dep, DeployedAt: deployed}
}

func week() Input { return Input{Repo: "o/r", From: t0, To: t0.AddDate(0, 0, 7)} }

func TestCompute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input func() Input
		check func(t *testing.T, r Report)
	}{
		{
			name: "no deployment signal reports lead time to the merge and says what is missing",
			input: func() Input {
				in := week()
				in.Items = []Item{itemA()}
				in.Outputs = []Output{outA(nil, nil)}
				return in
			},
			check: func(t *testing.T, r Report) {
				m := r.Total
				want(t, "lead time", m.LeadTime, &Quantiles{Count: 1, Median: hours(6), P90: hours(6)})
				want(t, "lead time end", m.LeadTimeEnd, EndMerged)
				want(t, "flow", m.Flow, &Quantiles{Count: 1, Median: hours(9), P90: hours(9)})
				want(t, "design", m.Segments[SegmentDesign], &Quantiles{Count: 1, Median: hours(1), P90: hours(1)})
				want(t, "queue", m.Segments[SegmentQueue], &Quantiles{Count: 1, Median: hours(2), P90: hours(2)})
				want(t, "build", m.Segments[SegmentBuild], &Quantiles{Count: 1, Median: hours(3), P90: hours(3)})
				want(t, "review", m.Segments[SegmentReview], &Quantiles{Count: 1, Median: hours(4), P90: hours(4)})
				want(t, "release", m.Segments[SegmentRelease], (*Quantiles)(nil))
				want(t, "frequency", m.DeploymentFrequency, (*float64)(nil))
				want(t, "change failure rate", m.ChangeFailureRate, (*float64)(nil))
				want(t, "recovery", m.RecoveryTime, (*Quantiles)(nil))
				want(t, "items", m.Items, []string{"a"})
				if len(r.Missing) != 1 || !strings.Contains(r.Missing[0], "docs/dora.md") || !strings.Contains(r.Missing[0], "release segment") {
					t.Errorf("missing = %q, want one note naming what is unavailable and docs/dora.md", r.Missing)
				}
			},
		},
		{
			name: "a signal but no deployment in the window is zero per day, not unavailable",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				in.Items = []Item{itemA()}
				in.Outputs = []Output{outA(nil, nil)}
				in.Deployments = []Deployment{{ID: 9, Success: true, FinishedAt: h(-1)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "frequency", r.Total.DeploymentFrequency, f(0))
				want(t, "lead time", r.Total.LeadTime, (*Quantiles)(nil))
				want(t, "lead time end", r.Total.LeadTimeEnd, EndDeployed)
				want(t, "change failure rate", r.Total.ChangeFailureRate, (*float64)(nil))
				want(t, "missing", r.Missing, []string{})
			},
		},
		{
			name: "one deployment shipping several outputs",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				in.Items = []Item{itemA(), itemB()}
				in.Outputs = []Output{outA(id(1), at(20)), outB(id(1), at(20))}
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				m := r.Total
				want(t, "deployments", m.Deployments, 1)
				want(t, "frequency", m.DeploymentFrequency, f(1.0/7))
				// A: 4 to 20 is 16h; B: 5 to 20 is 15h. Nearest rank: median 15h, p90 16h.
				want(t, "lead time", m.LeadTime, &Quantiles{Count: 2, Median: hours(15), P90: hours(16)})
				want(t, "release", m.Segments[SegmentRelease], &Quantiles{Count: 2, Median: hours(8), P90: hours(10)})
				want(t, "change failure rate", m.ChangeFailureRate, f(0))
				want(t, "recovery", m.RecoveryTime, (*Quantiles)(nil))
				want(t, "items", m.Items, []string{"a", "b"})
			},
		},
		{
			name: "a failed deployment recovered by a fix",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				fix := Item{ID: "c", Source: "github", ClaimantKind: "cluster", Fix: true, CreatedAt: h(22), ReadyAt: at(22), ClaimedAt: at(23)}
				in.Items = []Item{itemA(), fix}
				in.Outputs = []Output{
					outA(id(1), at(20)),
					{ID: 3, ItemID: "c", FirstCommitAt: h(24), OpenedAt: h(25), MergedAt: at(27), DeploymentID: id(2), DeployedAt: at(30)},
				}
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}, {ID: 2, Success: true, FinishedAt: h(30)}}
				in.Failures = []Failure{{ID: 1, DeploymentID: id(1), DetectedAt: h(22), ResolvedAt: at(30)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				m := r.Total
				want(t, "change failure rate", m.ChangeFailureRate, f(0.5))
				want(t, "recovery", m.RecoveryTime, &Quantiles{Count: 1, Median: hours(8), P90: hours(8)})
				want(t, "open failures", m.OpenFailures, 0)
				want(t, "rework", m.ReworkRate, f(0.5))
				want(t, "items", m.Items, []string{"a", "c"})
			},
		},
		{
			name: "a deployment that reports failure counts against the rate but not the frequency",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}, {ID: 2, Success: false, FinishedAt: h(40)}, {ID: 3, Success: true, FinishedAt: h(44)}}
				in.Failures = []Failure{{ID: 1, DeploymentID: id(2), DetectedAt: h(40), ResolvedAt: at(44)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "deployments", r.Total.Deployments, 2)
				want(t, "frequency", r.Total.DeploymentFrequency, f(2.0/7))
				want(t, "change failure rate", r.Total.ChangeFailureRate, f(1.0/3))
				want(t, "recovery", r.Total.RecoveryTime, &Quantiles{Count: 1, Median: hours(4), P90: hours(4)})
			},
		},
		{
			name: "a revert blames the deployment that shipped the output and is no rework",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				in.Items = []Item{itemA()}
				in.Outputs = []Output{outA(id(1), at(20))}
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}, {ID: 2, Success: true, FinishedAt: h(28)}}
				in.Failures = []Failure{{ID: 1, DeploymentID: id(1), DetectedAt: h(25), ResolvedAt: at(28)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "change failure rate", r.Total.ChangeFailureRate, f(0.5))
				want(t, "recovery", r.Total.RecoveryTime, &Quantiles{Count: 1, Median: hours(3), P90: hours(3)})
				want(t, "rework", r.Total.ReworkRate, f(0))
			},
		},
		{
			name: "a failure with no recovery yet is open, not a recovery time",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}}
				in.Failures = []Failure{{ID: 1, DeploymentID: id(1), DetectedAt: h(22)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "recovery", r.Total.RecoveryTime, (*Quantiles)(nil))
				want(t, "open failures", r.Total.OpenFailures, 1)
				want(t, "change failure rate", r.Total.ChangeFailureRate, f(1))
			},
		},
		{
			name: "the window is half open: from is in, to is out",
			input: func() Input {
				in := week()
				in.DeploymentSignal = true
				end := in.To
				justBefore := end.Add(-time.Nanosecond)
				in.Items = []Item{itemA(), {ID: "late", CreatedAt: end}}
				in.Outputs = []Output{outA(id(1), &justBefore)}
				in.Deployments = []Deployment{
					{ID: 0, Success: true, FinishedAt: in.From},
					{ID: 1, Success: true, FinishedAt: justBefore},
					{ID: 2, Success: true, FinishedAt: end},
				}
				// Resolved exactly at the end: still open within the window.
				in.Failures = []Failure{{ID: 1, DeploymentID: id(1), DetectedAt: h(30), ResolvedAt: &end}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "deployments", r.Total.Deployments, 2)
				want(t, "lead time count", r.Total.LeadTime.Count, 1)
				want(t, "recovery", r.Total.RecoveryTime, (*Quantiles)(nil))
				want(t, "open failures", r.Total.OpenFailures, 1)
				want(t, "rework", r.Total.ReworkRate, f(0))
			},
		},
		{
			name: "times in other zones compare as instants",
			input: func() Input {
				in := week()
				tokyo := time.FixedZone("JST", 9*3600)
				in.From, in.To = in.From.In(tokyo), in.To.In(tokyo)
				in.DeploymentSignal = true
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(1).In(time.FixedZone("PST", -8*3600))}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "deployments", r.Total.Deployments, 1)
				want(t, "from", r.From, t0)
				if r.From.Location() != time.UTC {
					t.Errorf("from is in %v, want UTC", r.From.Location())
				}
			},
		},
		{
			name: "group by claimant kind: a deployment counts in every group it shipped",
			input: func() Input {
				in := week()
				in.GroupBy = ByClaimantKind
				in.DeploymentSignal = true
				in.Items = []Item{itemA(), itemB(), {ID: "u", CreatedAt: h(1)}}
				in.Outputs = []Output{outA(id(1), at(20)), outB(id(2), at(30))}
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(20)}, {ID: 2, Success: true, FinishedAt: h(30)}, {ID: 3, Success: true, FinishedAt: h(40)}}
				in.Failures = []Failure{{ID: 1, DeploymentID: id(2), DetectedAt: h(31), ResolvedAt: at(40)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "total deployments", r.Total.Deployments, 3)
				want(t, "groups", names(r.Groups), []string{"cluster", "local", None})
				cluster, local, none := r.Groups[0], r.Groups[1], r.Groups[2]
				want(t, "cluster deployments", cluster.Deployments, 1)
				want(t, "cluster change failure rate", cluster.ChangeFailureRate, f(0))
				want(t, "cluster recovery", cluster.RecoveryTime, (*Quantiles)(nil))
				want(t, "local deployments", local.Deployments, 1)
				want(t, "local change failure rate", local.ChangeFailureRate, f(1))
				want(t, "local recovery", local.RecoveryTime, &Quantiles{Count: 1, Median: hours(9), P90: hours(9)})
				want(t, "none deployments", none.Deployments, 0)
				want(t, "none items", none.Items, []string{})
				want(t, "total recovery", r.Total.RecoveryTime.Count, 1)
			},
		},
		{
			name: "group by source",
			input: func() Input {
				in := week()
				in.GroupBy = BySource
				in.Items = []Item{itemA(), itemB()}
				in.Outputs = []Output{outA(nil, nil), outB(nil, nil)}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "groups", names(r.Groups), []string{"github", None})
				want(t, "github items", r.Groups[0].Items, []string{"a"})
				want(t, "none items", r.Groups[1].Items, []string{"b"})
			},
		},
		{
			name: "group by week buckets in UTC weeks clipped to the window",
			input: func() Input {
				in := week()
				in.GroupBy = ByWeek
				in.From, in.To = h(48), h(48+7*24) // Wednesday to Wednesday
				in.DeploymentSignal = true
				in.Deployments = []Deployment{{ID: 1, Success: true, FinishedAt: h(50)}, {ID: 2, Success: true, FinishedAt: h(7*24 + 1)}}
				return in
			},
			check: func(t *testing.T, r Report) {
				want(t, "groups", names(r.Groups), []string{"2026-11-02", "2026-11-09"})
				// Five days of the first week, two of the second.
				want(t, "first week frequency", r.Groups[0].DeploymentFrequency, f(1.0/5))
				want(t, "second week frequency", r.Groups[1].DeploymentFrequency, f(1.0/2))
				want(t, "total", r.Total.Deployments, 2)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Compute(tc.input())
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, r)
		})
	}
}

func TestComputeRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   Input
	}{
		{"empty window", Input{From: t0, To: t0}},
		{"backwards window", Input{From: h(1), To: t0}},
		{"unknown group", Input{From: t0, To: h(1), GroupBy: "repo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Compute(tc.in); !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestQuantiles(t *testing.T) {
	for _, tc := range []struct {
		xs   []float64
		want *Quantiles
	}{
		{nil, nil},
		{[]float64{7}, &Quantiles{Count: 1, Median: 7, P90: 7}},
		{[]float64{2, 1}, &Quantiles{Count: 2, Median: 1, P90: 2}},
		{[]float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}, &Quantiles{Count: 10, Median: 5, P90: 9}},
	} {
		want(t, "quantiles", quantiles(tc.xs), tc.want)
	}
}

func TestWeekStart(t *testing.T) {
	for _, tc := range []struct{ in, want time.Time }{
		{t0, t0},
		{h(6*24 + 23), t0}, // Sunday night
		{time.Date(2026, 11, 2, 8, 0, 0, 0, time.FixedZone("JST", 9*3600)), t0.AddDate(0, 0, -7)}, // Sunday 23:00 UTC
	} {
		want(t, "week start of "+tc.in.String(), weekStart(tc.in), tc.want)
	}
}

func names(groups []Metrics) []string {
	out := []string{}
	for _, g := range groups {
		out = append(out, g.Group)
	}
	return out
}

func want[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %s, want %s", what, show(got), show(want))
	}
}

func show(v any) string {
	switch x := v.(type) {
	case *float64:
		if x != nil {
			return fmt.Sprint(*x)
		}
	case *Quantiles:
		if x != nil {
			return fmt.Sprintf("%+v", *x)
		}
	}
	return fmt.Sprintf("%v", v)
}
