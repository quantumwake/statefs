package procsession

// host.go is the session a host or the person named for this process,
// read from the environment. It is a table of variable names, not hook
// code: the hosts set the variables, and every tool reads them the same
// way.

import (
	"encoding/json"
	"os"
	"strings"
)

// HostVars are the variables that name a session, in the order they win
// (docs/design/identity-home.md, ruling 4). STATEFS_SESSION is the
// product's own name and comes first; PARLEY_SESSION is the name parley
// set before the package moved here; the agent hosts' own names follow.
// A process runs in one host, so two host ids are never combined.
//
//   - CLAUDE_CODE_SESSION_ID: Claude Code.
//   - GROK_SESSION_ID: Grok.
//   - CODEX_THREAD_ID: Codex (the rollout id, which is the session_id on
//     its hooks).
//   - CURSOR_CONVERSATION_ID: Cursor Agent.
//
// Antigravity names its session inside JSON (AntigravityVar), read last.
var HostVars = []string{
	"STATEFS_SESSION",
	"PARLEY_SESSION",
	"CLAUDE_CODE_SESSION_ID",
	"GROK_SESSION_ID",
	"CODEX_THREAD_ID",
	"CURSOR_CONVERSATION_ID",
}

// AntigravityVar holds Antigravity's source metadata, a JSON object whose
// tool.conversationId is the session.
const AntigravityVar = "ANTIGRAVITY_SOURCE_METADATA"

// Host answers the session a host or the person named, and the variable
// it came from. Both are "" when nothing names one.
func Host() (id, source string) {
	return hostFrom(os.Getenv)
}

// hostFrom is Host over any environment (tests pass a map's lookup).
func hostFrom(getenv func(string) string) (string, string) {
	for _, k := range HostVars {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v, k
		}
	}

	if id := antigravityConversationID(getenv(AntigravityVar)); id != "" {
		return id, AntigravityVar
	}

	return "", ""
}

// Current answers this process's session id and where it came from: the
// host's variable when one is set ("from STATEFS_SESSION"), otherwise the
// derived id and its owner ("derived from tty session leader pid 4242").
// Every process has one.
func Current() (id, source string) {
	if id, k := Host(); id != "" {
		return id, "from " + k
	}

	id, o := Self()
	return id, o.Describe()
}

// antigravityConversationID reads the session out of Antigravity's
// metadata. A missing or empty conversationId is no session; the raw
// string is never taken as one.
func antigravityConversationID(meta string) string {
	meta = strings.TrimSpace(meta)
	if meta == "" {
		return ""
	}

	var body struct {
		Tool struct {
			ConversationID string `json:"conversationId"`
		} `json:"tool"`
	}
	if err := json.Unmarshal([]byte(meta), &body); err != nil {
		return ""
	}

	return strings.TrimSpace(body.Tool.ConversationID)
}
