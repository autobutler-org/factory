// Package observability holds no code: its test checks the dashboards and
// alert rules beside it. Every file must parse, every panel and rule must
// have what Grafana and Prometheus need, every expression must have balanced
// brackets and quotes, and every metric and label an expression names must
// be in the catalog in docs/observability.md (emitted or pending) or the
// standard instrumentation it lists. It is not a full PromQL parser.
package observability

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

var (
	catalogRow = regexp.MustCompile("^\\| `([a-z_]+)` \\| ([a-z]+) \\|([^|]*)\\|")
	backticked = regexp.MustCompile("`([a-z_]+)`")
	metricName = regexp.MustCompile(`\b(?:factory|http_server|db_client)_[a-z_]+\b`)
	// grouping is the label list of by (...) or without (...).
	grouping = regexp.MustCompile(`\b(?:by|without|on|ignoring)\s*\(([^)]*)\)`)
	// matcher is one label matcher inside {...}.
	matcher = regexp.MustCompile(`([a-z_]+)\s*(?:=~|!~|!=|=)\s*"`)
	// selector is the {...} of a series selector.
	selector = regexp.MustCompile(`\{([^}]*)\}`)
)

// known is every metric the server exports or will export, by name as
// Prometheus renders it, with its labels.
type known map[string][]string

// standard is the standard instrumentation docs/observability.md lists.
func standard() known {
	return known{
		"http_server_request_duration_seconds": {"http_request_method", "http_response_status_code", "http_route", "network_protocol_name", "network_protocol_version", "server_address", "url_scheme"},
		"db_client_connection_count":           {"db_client_connection_state", "db_client_connection_pool_name"},
		"db_client_connection_max":             {"db_client_connection_pool_name"},
	}
}

func readCatalog(t *testing.T) known {
	t.Helper()
	raw, err := os.ReadFile("../../docs/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	k := standard()
	for line := range strings.SplitSeq(string(raw), "\n") {
		m := catalogRow.FindStringSubmatch(line)
		if m == nil || !strings.HasPrefix(m[1], "factory_") {
			continue
		}
		labels := []string{}
		for _, l := range backticked.FindAllStringSubmatch(m[3], -1) {
			labels = append(labels, l[1])
		}
		k[m[1]] = labels
		if m[2] == "histogram" {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				k[m[1]+suffix] = append(slices.Clone(labels), "le")
			}
		}
	}
	if _, ok := k["factory_work_items"]; !ok {
		t.Fatal("found no catalog rows in docs/observability.md")
	}
	return k
}

// checkExpr reports what is wrong with one expression.
func checkExpr(k known, expr string) []string {
	var problems []string
	if strings.TrimSpace(expr) == "" {
		return []string{"empty expression"}
	}
	if strings.Count(expr, `"`)%2 != 0 {
		problems = append(problems, "unbalanced quotes")
	}
	pairs := map[rune]rune{')': '(', ']': '[', '}': '{'}
	var stack []rune
	for _, r := range expr {
		switch r {
		case '(', '[', '{':
			stack = append(stack, r)
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != pairs[r] {
				return append(problems, "unbalanced "+string(r))
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) > 0 {
		problems = append(problems, "unclosed "+string(stack[len(stack)-1]))
	}
	names := metricName.FindAllString(expr, -1)
	if len(names) == 0 {
		problems = append(problems, "names no factory metric")
	}
	labels := map[string]bool{"instance": true, "pod": true}
	for _, name := range names {
		ls, ok := k[name]
		if !ok {
			problems = append(problems, name+" is not in docs/observability.md")
		}
		for _, l := range ls {
			labels[l] = true
		}
	}
	var used []string
	for _, g := range grouping.FindAllStringSubmatch(expr, -1) {
		for l := range strings.SplitSeq(g[1], ",") {
			if l = strings.TrimSpace(l); l != "" {
				used = append(used, l)
			}
		}
	}
	for _, sel := range selector.FindAllStringSubmatch(expr, -1) {
		for _, m := range matcher.FindAllStringSubmatch(sel[1], -1) {
			used = append(used, m[1])
		}
	}
	for _, l := range used {
		if !labels[l] {
			problems = append(problems, "label "+l+" is on none of "+strings.Join(names, ", "))
		}
	}
	return problems
}

func TestCheckExprCatchesMistakes(t *testing.T) {
	k := readCatalog(t)
	tests := []struct {
		expr string
		ok   bool
	}{
		{`sum by (state) (max without (instance, pod) (factory_work_items))`, true},
		{`histogram_quantile(0.9, sum by (le) (rate(factory_work_claim_wait_seconds_bucket[5m])))`, true},
		{`sum(factory_work_item)`, false},
		{`sum by (repo) (factory_work_items)`, false},
		{`factory_workers{kind="cluster"`, false},
		{`factory_workers{kind="cluster}`, false},
		{`sum(rate(factory_work_attempts_total[5m])))`, false},
		{`factory_adapter_deliveries_total{result="error"}`, true},
		{`up`, false},
	}
	for _, tt := range tests {
		if got := checkExpr(k, tt.expr); (len(got) == 0) != tt.ok {
			t.Errorf("%s: problems %v, want ok %v", tt.expr, got, tt.ok)
		}
	}
}

type variable struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Query string `json:"query"`
}

type dashboard struct {
	UID        string `json:"uid"`
	Title      string `json:"title"`
	Templating struct {
		List []variable `json:"list"`
	} `json:"templating"`
	Panels []struct {
		Title      string `json:"title"`
		Type       string `json:"type"`
		Datasource struct {
			UID string `json:"uid"`
		} `json:"datasource"`
		GridPos struct {
			W int `json:"w"`
			H int `json:"h"`
		} `json:"gridPos"`
		Targets []struct {
			RefID string `json:"refId"`
			Expr  string `json:"expr"`
		} `json:"targets"`
	} `json:"panels"`
}

func TestDashboards(t *testing.T) {
	k := readCatalog(t)
	files, err := filepath.Glob("dashboards/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards: %v", err)
	}
	uids := map[string]string{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if d.UID == "" || d.Title == "" || len(d.Panels) == 0 {
			t.Errorf("%s: needs a uid, a title and panels", file)
		}
		if other, ok := uids[d.UID]; ok {
			t.Errorf("%s and %s share the uid %s", file, other, d.UID)
		}
		uids[d.UID] = file
		if !slices.Contains(d.Templating.List, variable{Name: "datasource", Type: "datasource", Query: "prometheus"}) {
			t.Errorf("%s: needs the datasource variable of type prometheus", file)
		}
		for _, p := range d.Panels {
			where := file + ": panel " + p.Title
			if p.Title == "" || p.Type == "" || p.GridPos.W == 0 || p.GridPos.H == 0 || len(p.Targets) == 0 {
				t.Errorf("%s: needs a title, a type, a size and targets", where)
			}
			if p.Datasource.UID != "${datasource}" {
				t.Errorf("%s: datasource %q, want ${datasource}", where, p.Datasource.UID)
			}
			for _, target := range p.Targets {
				for _, problem := range checkExpr(k, target.Expr) {
					t.Errorf("%s, target %s: %s", where, target.RefID, problem)
				}
			}
		}
	}
}

type ruleFile struct {
	Groups []struct {
		Name  string `json:"name"`
		Rules []struct {
			Alert       string            `json:"alert"`
			Expr        string            `json:"expr"`
			For         string            `json:"for"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"rules"`
	} `json:"groups"`
}

func TestAlertRules(t *testing.T) {
	k := readCatalog(t)
	files, err := filepath.Glob("alerts/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no alert rules: %v", err)
	}
	alerts := map[string]bool{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var rf ruleFile
		if err := yaml.UnmarshalStrict(raw, &rf); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if len(rf.Groups) == 0 {
			t.Errorf("%s: no rule groups", file)
		}
		for _, g := range rf.Groups {
			if g.Name == "" || len(g.Rules) == 0 {
				t.Errorf("%s: a group needs a name and rules", file)
			}
			for _, r := range g.Rules {
				where := file + ": " + r.Alert
				if r.Alert == "" || alerts[r.Alert] {
					t.Errorf("%s: every rule needs an alert name of its own", where)
				}
				alerts[r.Alert] = true
				if r.For != "" {
					if _, err := time.ParseDuration(r.For); err != nil {
						t.Errorf("%s: for %q: %v", where, r.For, err)
					}
				}
				if s := r.Labels["severity"]; s != "warning" && s != "critical" {
					t.Errorf("%s: severity %q, want warning or critical", where, s)
				}
				if r.Annotations["summary"] == "" || r.Annotations["description"] == "" {
					t.Errorf("%s: needs a summary and a description", where)
				}
				for _, problem := range checkExpr(k, r.Expr) {
					t.Errorf("%s: %s", where, problem)
				}
			}
		}
	}
}

// TestOperationsExplainsEveryAlert checks that docs/operations.md says what
// each alert means and what to do about it.
func TestOperationsExplainsEveryAlert(t *testing.T) {
	raw, err := os.ReadFile("../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := os.ReadFile("alerts/factory.rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`alert: (\w+)`).FindAllStringSubmatch(string(rules), -1) {
		if !strings.Contains(string(raw), "`"+m[1]+"`") {
			t.Errorf("docs/operations.md does not explain %s", m[1])
		}
	}
}
