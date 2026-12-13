package sessionexec

// Wire messages exchanged as newline-delimited JSON (NDJSON) over the session
// agent's Unix domain socket. Each connection serves one request (ping or exec).

const (
	opPing = "ping"
	opExec = "exec"

	msgCancel = "cancel"

	eventPong   = "pong"
	eventStdout = "stdout"
	eventStderr = "stderr"
	eventExit   = "exit"

	// streamChunkBytes caps each streamed stdout or stderr frame.
	streamChunkBytes = 32 * 1024
)

type request struct {
	Op       string   `json:"op"`
	Argv     []string `json:"argv,omitempty"`
	Dir      string   `json:"dir,omitempty"`
	EnvMode  string   `json:"env_mode,omitempty"`
	ExtraEnv []string `json:"extra_env,omitempty"`
	Stdin    []byte   `json:"stdin,omitempty"`
}

type controlMsg struct {
	Type string `json:"type"`
}

type event struct {
	Type      string `json:"type"`
	Data      []byte `json:"data,omitempty"`
	Code      int    `json:"code,omitempty"`
	NotFound  bool   `json:"not_found,omitempty"`
	WaitDelay bool   `json:"wait_delay,omitempty"`
	Error     string `json:"error,omitempty"`
}
