package worker

import "github.com/autobutler-org/factory/internal/sessionexec"

// Thin wrappers around sessionexec's environment helpers so callers and tests
// inside package worker share the exact same allowlist as the session agent.

func baseEnv() []string      { return sessionexec.BaseEnv() }
func basePrefixes() []string { return sessionexec.BasePrefixes() }

func filterEnv(environ, names, prefixes []string) []string {
	return sessionexec.FilterEnv(environ, names, prefixes)
}

func harnessEnv(environ []string) []string {
	return sessionexec.HarnessEnv(environ)
}

func withEnv(env []string, overrides ...string) []string {
	return sessionexec.WithEnv(env, overrides...)
}

func gateEnv(environ []string, scratch string) []string {
	return sessionexec.GateEnv(environ, scratch)
}
