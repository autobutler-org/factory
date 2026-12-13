package sessionexec

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// BaseEnv are the variables every session and gate sees, when present: what a
// shell, a toolchain, and an HTTPS client need to work, and nothing that grants
// access to factory credentials.
func BaseEnv() []string {
	return []string{
		"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "LANG", "TZ", "TMPDIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
	}
}

// BasePrefixes are the variable name prefixes every session and gate sees.
func BasePrefixes() []string { return []string{"LC_", "XDG_"} }

// HarnessPrefixes are added for agent sessions only: the harness's own login
// and settings, such as the model API key. XAI_ is the Grok CLI's login.
func HarnessPrefixes() []string { return []string{"ANTHROPIC_", "CLAUDE_", "XAI_"} }

// FilterEnv keeps the entries of environ whose names are in names or start
// with one of prefixes.
func FilterEnv(environ, names, prefixes []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return !slices.Contains(names, name) &&
			!slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	})
}

// HarnessEnv is the environment of an agent session: the base plus the
// harness's own settings.
func HarnessEnv(environ []string) []string {
	return FilterEnv(environ, BaseEnv(), slices.Concat(BasePrefixes(), HarnessPrefixes()))
}

// WithEnv returns a copy of env with each KEY=VALUE entry in overrides
// replacing any existing entry for the same KEY, or appended if absent.
func WithEnv(env []string, overrides ...string) []string {
	out := slices.Clone(env)
	for _, entry := range overrides {
		key, _, _ := strings.Cut(entry, "=")
		out = slices.DeleteFunc(out, func(existing string) bool {
			name, _, _ := strings.Cut(existing, "=")
			return name == key
		})
		out = append(out, entry)
	}
	return out
}

// GateEnv is the environment of the gate and of git: the base only, with
// HOME and TMPDIR pointed at scratch so nothing is read from, or left in,
// the user's home. The model API key never reaches the gate.
func GateEnv(environ []string, scratch string) []string {
	env := slices.DeleteFunc(FilterEnv(environ, BaseEnv(), BasePrefixes()), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"}, name)
	})
	return append(env, "HOME="+scratch, "TMPDIR="+scratch)
}

// PreviewEnv is the environment of a live preview server: the scrubbed gate
// environment with only allowlisted preview variables (PORT and HOST) from
// extra layered on top. Credentials and model keys never reach the preview.
func PreviewEnv(base []string, scratch string, extra []string) []string {
	env := GateEnv(base, scratch)
	if allowed := filterPreviewExtra(extra); len(allowed) > 0 {
		env = WithEnv(env, allowed...)
	}
	return env
}

func filterPreviewExtra(extra []string) []string {
	var allowed []string
	for _, entry := range extra {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (key == "PORT" || key == "HOST") {
			allowed = append(allowed, entry)
		}
	}
	return allowed
}

// RemoveTree removes path and everything under it, even when a gate or session
// left directories in it read-only, as Go does its module cache (#126). It
// makes each directory in the tree writable by its owner; it does not follow
// symlinks, so nothing outside the tree changes.
func RemoveTree(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
