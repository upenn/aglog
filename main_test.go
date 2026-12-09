package main

import (
	"strings"
	"testing"
)

// TestUsageTextExposes008Surfaces is the executable pin for M008-AC-7's
// "main.go usage" clause: the CLI usage text must expose the migration-008
// surfaces — session-start harness/model/provider/reasoning, usage writes,
// the re-mint MCP tool, and the legacy-vs-derived telemetry distinction
// (spec §3.2 write surfaces; the CLI and MCP are one shared domain
// implementation). The acceptance report recorded one known gap — the
// missing `aglog actor remint` CLI usage line (main.go was outside the
// fixtures task's additive scope) — which the parent closed in the same
// pass; the assertions below pin the final text.
func TestUsageTextExposes008Surfaces(t *testing.T) {
	for _, want := range []string{
		"aglog session start --actor A --project P",
		"[--model M] [--provider P]",
		"[--provider-endpoint E]",
		"[--provider-kind K]",
		"[--reasoning-level R]",
		"[--harness H]",
		"aglog usage add --provider P --model M [--session id] [--activity id]",
		"[--telemetry path|-]",
		"ONE per-use ModelUsage (never",
		"modifies Session.model/provider",
		"aglog_usage",
		"aglog_actor_remint",
		"aglog actor remint --from Actor/<slug>",
		"Model/provider telemetry (legacy vs derived)",
		"--reasoning-level requires both --model and",
		"--harness is valid only for non-human actors",
		"reject userinfo/query/fragment",
	} {
		if !strings.Contains(usageText, want) {
			t.Fatalf("usageText missing migration-008 surface %q", want)
		}
	}
}
