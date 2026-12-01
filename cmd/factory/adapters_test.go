package main

import (
	"net/http"
	"testing"
)

func TestAdaptersReplay(t *testing.T) {
	const base = "POST /api/v1/adapters/github/deliveries/"
	routes := map[string]reply{
		base + "d1/replay":   ok(`{"result":"applied","reason":""}`),
		base + "d2/replay":   ok(`{"result":"ignored","reason":"change 1 (transition o/r#1): already ready"}`),
		base + "d3/replay":   ok(`{"result":"rejected","reason":"decode the issues payload: unexpected end of JSON input"}`),
		base + "nope/replay": apiError(http.StatusNotFound, "not_found", "delivery nope from github: not found"),
		"POST /api/v1/adapters/jira/deliveries/d1/replay": apiError(http.StatusServiceUnavailable, "adapter_not_configured", "this server has no input adapter for source \\\"jira\\\""),
		base + "boom/replay":                              apiError(http.StatusInternalServerError, "internal", "internal error"),
	}
	cases := map[string][]string{
		"replay":            {"adapters", "replay", "d1"},
		"replay_json":       {"adapters", "replay", "--output", "json", "d1"},
		"replay_ignored":    {"adapters", "replay", "d2"},
		"replay_rejected":   {"adapters", "replay", "d3"},
		"replay_not_found":  {"adapters", "replay", "nope"},
		"replay_no_adapter": {"adapters", "replay", "--source", "jira", "d1"},
		"replay_failed":     {"adapters", "replay", "boom"},
		"replay_no_id":      {"adapters", "replay"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fakeServer(t, routes)
			golden(t, "adapters/"+name, transcript(t.Context(), args...))
		})
	}
}
