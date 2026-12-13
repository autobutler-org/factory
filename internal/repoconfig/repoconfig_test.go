package repoconfig

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/plan"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse(Path, []byte(`gate = "make check"`))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Gate: "make check", GateTimeout: DefaultGateTimeout, SessionTimeout: DefaultSessionTimeout, ReviewRounds: 3, Merge: true}
	if cfg.Gate != want.Gate || cfg.GateTimeout != want.GateTimeout || cfg.SessionTimeout != want.SessionTimeout ||
		cfg.ReviewRounds != want.ReviewRounds || cfg.Merge != want.Merge || cfg.RequireApproval || cfg.After != nil || cfg.Image != "" ||
		cfg.Preview != nil || !slices.Equal(cfg.ProductionEnvironments, DefaultProductionEnvironments()) {
		t.Errorf("Parse = %+v, want %+v", cfg, want)
	}
	if got, def := cfg.Plan(), plan.DefaultRepoConfig(); got.ReviewRounds != def.ReviewRounds || got.Merge != def.Merge || got.RequireApproval != def.RequireApproval || got.Preview != nil {
		t.Errorf("Plan() = %+v, want the planner's default %+v", got, def)
	}
}

func TestParseEveryKey(t *testing.T) {
	cfg, err := Parse(Path, []byte(`
gate = "make check test"
gate_timeout = "5m"
session_timeout = "45m"
review_rounds = 0
require_approval = true
after = ["o/a"]
image = "ghcr.io/autobutler-org/quark-worker:1.2"

[automate]
merge = "off"

[delivery]
production_environments = ["prod", "prod-eu"]

[preview]
command = "make preview"
port = 3000
ready_path = "/healthz"
ttl = "4h"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gate != "make check test" || cfg.GateTimeout != 5*time.Minute || cfg.SessionTimeout != 45*time.Minute ||
		cfg.ReviewRounds != 0 || !cfg.RequireApproval || cfg.Merge || !slices.Equal(cfg.After, []string{"o/a"}) ||
		cfg.Image != "ghcr.io/autobutler-org/quark-worker:1.2" || !slices.Equal(cfg.ProductionEnvironments, []string{"prod", "prod-eu"}) ||
		cfg.Preview == nil || *cfg.Preview != (PreviewConfig{Command: "make preview", Port: 3000, ReadyPath: "/healthz", TTL: 4 * time.Hour}) {
		t.Errorf("Parse = %+v", cfg)
	}
	if p := cfg.Plan(); p.ReviewRounds != 0 || !p.RequireApproval || p.Merge || !slices.Equal(p.After, []string{"o/a"}) || p.Image != cfg.Image ||
		p.Preview == nil || *p.Preview != (plan.PreviewConfig{Port: 3000, ReadyPath: "/healthz", TTL: "4h0m0s"}) {
		t.Errorf("Plan() = %+v", p)
	}
}

func TestParsePreviewDefaults(t *testing.T) {
	cfg, err := Parse(Path, []byte(`
gate = "make check"

[preview]
command = "npm run dev"
port = 5173
`))
	if err != nil {
		t.Fatal(err)
	}
	want := PreviewConfig{Command: "npm run dev", Port: 5173, ReadyPath: "", TTL: DefaultPreviewTTL}
	if cfg.Preview == nil || *cfg.Preview != want {
		t.Fatalf("Preview = %+v, want %+v", cfg.Preview, want)
	}
	wantPlan := plan.PreviewConfig{Port: 5173, TTL: DefaultPreviewTTL.String()}
	if p := cfg.Plan(); p.Preview == nil || *p.Preview != wantPlan {
		t.Fatalf("Plan().Preview = %+v, want %+v", p.Preview, wantPlan)
	}
}

func TestParseRejects(t *testing.T) {
	for _, tc := range []struct {
		name, data, want string
	}{
		{"empty file", ``, "gate is missing"},
		{"blank gate", `gate = "  "`, "gate is missing"},
		{"unknown key", "gate = \"x\"\ngaet = \"y\"", "unknown key(s) gaet"},
		{"unknown automate key", "gate = \"x\"\n[automate]\nmerj = \"on\"", "automate.merj"},
		{"bad toml", `gate = `, "fix the TOML"},
		{"gate not a string", `gate = 3`, "fix the TOML"},
		{"bad duration", "gate = \"x\"\ngate_timeout = \"soon\"", `gate_timeout = "soon" is not a positive duration`},
		{"zero duration", "gate = \"x\"\nsession_timeout = \"0s\"", "session_timeout"},
		{"negative rounds", "gate = \"x\"\nreview_rounds = -1", "must not be negative"},
		{"blank image", "gate = \"x\"\nimage = \" \"", "is empty or not one image reference"},
		{"image with spaces", "gate = \"x\"\nimage = \"ghcr.io/o/x:1 y\"", "image"},
		{"bad switch", "gate = \"x\"\n[automate]\nmerge = \"yes\"", `automate.merge = "yes" is not a legal value`},
		{"no production environments", "gate = \"x\"\n[delivery]\nproduction_environments = []", "must name at least one environment"},
		{"blank production environment", "gate = \"x\"\n[delivery]\nproduction_environments = [\"prod\", \" \"]", "production_environments"},
		{"preview missing command", "gate = \"x\"\n[preview]\nport = 3000", "preview.command"},
		{"preview blank command", "gate = \"x\"\n[preview]\ncommand = \"  \"\nport = 3000", "preview.command"},
		{"preview missing port", "gate = \"x\"\n[preview]\ncommand = \"make preview\"", "preview.port"},
		{"preview privileged port", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 80", "preview.port"},
		{"preview out of range port", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 70000", "preview.port"},
		{"preview bad ready_path", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 3000\nready_path = \"healthz\"", "preview.ready_path"},
		{"preview bad ttl", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 3000\nttl = \"forever\"", "preview.ttl"},
		{"preview non-positive ttl", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 3000\nttl = \"0s\"", "preview.ttl"},
		{"preview negative ttl", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 3000\nttl = \"-1h\"", "preview.ttl"},
		{"preview unknown key", "gate = \"x\"\n[preview]\ncommand = \"make preview\"\nport = 3000\nextra = 1", "preview.extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(Path, []byte(tc.data))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), Path) {
				t.Errorf("Parse = %v, want ErrInvalid naming %s and saying %q", err, Path, tc.want)
			}
		})
	}
}
