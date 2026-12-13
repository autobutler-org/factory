// Package repoconfig parses and validates the factory config a repository
// tracks at [Path]. It was ported from schmeide's internal/repoconfig.
//
// The worker reads the file from the base branch, before any agent session
// runs, so a session cannot weaken its own gate. The package only parses:
// it does not read git or the file system, and it does not plan. The keys
// that shape the step graph (review_rounds, require_approval, after,
// [automate] merge) are parsed and validated here so a typo fails, and
// [Config.Plan] turns them into a plan.RepoConfig; feeding that to the
// planner is the server's job.
//
// # Schema
//
// The file is TOML. Unknown keys are an error so typos do not pass silently.
//
//	# .factory/config.toml
//
//	# Required. Shell command a change must pass before its pull request opens.
//	gate = "make check"
//
//	# Optional. How long the gate may run. A Go duration. Absent means 30m.
//	gate_timeout = "30m"
//
//	# Optional. How long one agent session may run. A Go duration. Absent
//	# means 2h.
//	session_timeout = "2h"
//
//	# Optional. Review rounds to plan; 0 skips review. Absent means 3.
//	review_rounds = 3
//
//	# Optional. Wait for a human approval before merging. Absent means false.
//	require_approval = false
//
//	# Optional. Repositories of the same work item whose chains finish first.
//	after = ["autobutler-org/quark"]
//
//	# Optional. The dev container image this repository's agent sandboxes
//	# run in: a full reference with registry host and a tag or digest.
//	# Absent means the server's default worker image. The server runs it
//	# only if it is under one of the server's allowed image prefixes
//	# (--launcher-allowed-images); otherwise the work item is blocked.
//	image = "ghcr.io/autobutler-org/quark-worker:1.4.0"
//
//	[automate]
//	# "on" merges (or enqueues) the pull request once it is ready; "off"
//	# leaves it for a person. Absent or empty means "on".
//	merge = "on"
//
//	[delivery]
//	# Optional. The deployment environments that count as production for
//	# the delivery metrics (docs/dora.md). Absent means ["production"].
//	production_environments = ["production"]
//
//	[preview]
//	# Optional. Serve a live preview of in-review work from its own sandbox.
//	command = "make preview"
//	port = 3000
//	ready_path = "/healthz"
//	ttl = "8h"
package repoconfig

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/autobutler-org/factory/internal/plan"
	"github.com/pelletier/go-toml/v2"
)

// Path is the config file location relative to the repository root.
const Path = ".factory/config.toml"

const (
	// DefaultGateTimeout is the gate deadline when gate_timeout is absent.
	DefaultGateTimeout = 30 * time.Minute
	// DefaultSessionTimeout is the session deadline when session_timeout is
	// absent.
	DefaultSessionTimeout = 2 * time.Hour
	// DefaultPreviewTTL is how long a preview stays up when preview.ttl is absent.
	DefaultPreviewTTL = 8 * time.Hour
)

// Switch values for the [automate] table.
const (
	On  = "on"
	Off = "off"
)

// ErrInvalid is returned for a config file that cannot be used: malformed
// TOML, an unknown key, a missing gate, or a bad value. Retrying does not
// change it; the repository's config has to be fixed.
var ErrInvalid = errors.New("invalid repository config")

// PreviewConfig configures live previews served from an in-review pod.
type PreviewConfig struct {
	// Command is the shell command that starts the preview server.
	Command string
	// Port is the unprivileged TCP port (1024..65535) the preview listens on.
	Port int
	// ReadyPath is an optional HTTP path starting with "/" polled for readiness.
	ReadyPath string
	// TTL is how long a preview runs before expiring.
	TTL time.Duration
}

// Config is one repository's factory configuration.
type Config struct {
	// Gate is the command a change must pass.
	Gate string
	// GateTimeout is how long one gate run may take.
	GateTimeout time.Duration
	// SessionTimeout is how long one agent session may take.
	SessionTimeout time.Duration
	// ReviewRounds is how many review rounds the planner unrolls.
	ReviewRounds int
	// RequireApproval adds a wait for a human approval before merge.
	RequireApproval bool
	// Merge has the factory merge the pull request; off leaves it for a person.
	Merge bool
	// After names repositories of the same item whose chains finish first.
	After []string
	// Image is the dev container image the repository's sandboxes run in;
	// empty means the server's default. Parse checks only that it is one
	// word; the server checks it against its allowlist.
	Image string
	// ProductionEnvironments are the deployment environments whose
	// deployments count as production for the delivery metrics.
	ProductionEnvironments []string
	// Preview configures live previews when [preview] is set; nil when absent.
	Preview *PreviewConfig
}

// DefaultProductionEnvironments are the production environments of a
// repository whose config names none, or that has no config.
func DefaultProductionEnvironments() []string { return []string{"production"} }

// Plan is the part of c the planner reads.
func (c Config) Plan() plan.RepoConfig {
	var preview *plan.PreviewConfig
	if c.Preview != nil {
		preview = &plan.PreviewConfig{
			Port:      c.Preview.Port,
			ReadyPath: c.Preview.ReadyPath,
			TTL:       c.Preview.TTL.String(),
		}
	}
	return plan.RepoConfig{
		ReviewRounds:    c.ReviewRounds,
		RequireApproval: c.RequireApproval,
		Merge:           c.Merge,
		After:           c.After,
		Image:           c.Image,
		Preview:         preview,
	}
}

// file is the TOML shape of [Config].
type file struct {
	Gate            string   `toml:"gate"`
	GateTimeout     string   `toml:"gate_timeout"`
	SessionTimeout  string   `toml:"session_timeout"`
	ReviewRounds    *int     `toml:"review_rounds"`
	RequireApproval bool     `toml:"require_approval"`
	After           []string `toml:"after"`
	Image           *string  `toml:"image"`
	Automate        struct {
		Merge string `toml:"merge"`
	} `toml:"automate"`
	Delivery struct {
		ProductionEnvironments []string `toml:"production_environments"`
	} `toml:"delivery"`
	Preview *struct {
		Command   string `toml:"command"`
		Port      int    `toml:"port"`
		ReadyPath string `toml:"ready_path"`
		TTL       string `toml:"ttl"`
	} `toml:"preview"`
}

// Parse validates config bytes. name, usually the path, is used in error
// messages, which say how to fix the file.
func Parse(name string, data []byte) (Config, error) {
	var raw file
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			keys := make([]string, 0, len(strict.Errors))
			for _, e := range strict.Errors {
				keys = append(keys, strings.Join(e.Key(), "."))
			}
			return Config{}, fmt.Errorf("%w: %s: unknown key(s) %s; remove them or fix the spelling", ErrInvalid, name, strings.Join(keys, ", "))
		}
		return Config{}, fmt.Errorf("%w: %s: fix the TOML: %w", ErrInvalid, name, err)
	}
	if strings.TrimSpace(raw.Gate) == "" {
		return Config{}, fmt.Errorf("%w: %s: gate is missing or empty; set gate = \"<command>\", e.g. gate = \"make check\"", ErrInvalid, name)
	}
	gateTimeout, err := duration(name, "gate_timeout", raw.GateTimeout, DefaultGateTimeout)
	if err != nil {
		return Config{}, err
	}
	sessionTimeout, err := duration(name, "session_timeout", raw.SessionTimeout, DefaultSessionTimeout)
	if err != nil {
		return Config{}, err
	}
	rounds := plan.DefaultRepoConfig().ReviewRounds
	if raw.ReviewRounds != nil {
		rounds = *raw.ReviewRounds
	}
	if rounds < 0 {
		return Config{}, fmt.Errorf("%w: %s: review_rounds = %d must not be negative; set 0 to skip review", ErrInvalid, name, rounds)
	}
	var merge bool
	switch strings.TrimSpace(raw.Automate.Merge) {
	case On, "":
		merge = true
	case Off:
	default:
		return Config{}, fmt.Errorf("%w: %s: automate.merge = %q is not a legal value; set it to %q or %q", ErrInvalid, name, raw.Automate.Merge, On, Off)
	}
	var image string
	if raw.Image != nil {
		image = *raw.Image
		if strings.TrimSpace(image) == "" || strings.ContainsFunc(image, unicode.IsSpace) {
			return Config{}, fmt.Errorf("%w: %s: image = %q is empty or not one image reference; set a full reference such as image = \"ghcr.io/owner/name:tag\", or remove the key to use the default image", ErrInvalid, name, image)
		}
	}
	production := DefaultProductionEnvironments()
	if raw.Delivery.ProductionEnvironments != nil {
		production = raw.Delivery.ProductionEnvironments
		if len(production) == 0 || slices.ContainsFunc(production, func(e string) bool { return strings.TrimSpace(e) == "" }) {
			return Config{}, fmt.Errorf("%w: %s: delivery.production_environments = %q must name at least one environment and no empty ones; "+
				"remove the key to use [\"production\"]", ErrInvalid, name, production)
		}
	}
	var preview *PreviewConfig
	if raw.Preview != nil {
		if strings.TrimSpace(raw.Preview.Command) == "" {
			return Config{}, fmt.Errorf("%w: %s: preview.command is missing or empty; set command = \"<command>\" under [preview]", ErrInvalid, name)
		}
		if raw.Preview.Port < 1024 || raw.Preview.Port > 65535 {
			return Config{}, fmt.Errorf("%w: %s: preview.port = %d must be an unprivileged port between 1024 and 65535", ErrInvalid, name, raw.Preview.Port)
		}
		if raw.Preview.ReadyPath != "" && (!strings.HasPrefix(raw.Preview.ReadyPath, "/") || strings.ContainsFunc(raw.Preview.ReadyPath, unicode.IsSpace)) {
			return Config{}, fmt.Errorf("%w: %s: preview.ready_path = %q must start with \"/\" and contain no spaces", ErrInvalid, name, raw.Preview.ReadyPath)
		}
		ttl, err := duration(name, "preview.ttl", raw.Preview.TTL, DefaultPreviewTTL)
		if err != nil {
			return Config{}, err
		}
		preview = &PreviewConfig{
			Command:   raw.Preview.Command,
			Port:      raw.Preview.Port,
			ReadyPath: raw.Preview.ReadyPath,
			TTL:       ttl,
		}
	}
	return Config{
		ProductionEnvironments: production,
		Image:                  image,
		Gate:                   raw.Gate,
		GateTimeout:            gateTimeout,
		SessionTimeout:         sessionTimeout,
		ReviewRounds:           rounds,
		RequireApproval:        raw.RequireApproval,
		Merge:                  merge,
		After:                  raw.After,
		Preview:                preview,
	}, nil
}

// duration parses a positive Go duration; empty is fallback.
func duration(name, key, raw string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%w: %s: %s = %q is not a positive duration; set a duration such as %s = \"30m\"", ErrInvalid, name, key, raw, key)
	}
	return d, nil
}
