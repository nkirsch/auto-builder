// Package autobuilder holds the agent's command, so a runner can build a
// tenant repo that doesn't carry it (TENANCY.md).
package autobuilder

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

// BuildBoard is .claude/commands/build-board.md.
//
//go:embed .claude/commands/build-board.md
var BuildBoard string

// AgentToken derives the token a run's agent holds from the runner's
// RUN_TOKEN. One way, so the agent can't work back to the runner's, which
// alone reaches the runner API (claim, token, stage, finish).
func AgentToken(runToken string) string {
	m := hmac.New(sha256.New, []byte(runToken))
	m.Write([]byte("agent"))
	return hex.EncodeToString(m.Sum(nil))
}
