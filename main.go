package main

import (
	"fmt"
	"os"

	"github.com/upenn/aglog/internal"
)

const usageText = `aglog — agent activity knowledge graph (TerminusDB)

Usage:
  aglog init                                     create db + apply schema (idempotent;
                                               refuses pre-actor schemas and a populated
                                               pre-007 Artifact schema — run
                                               aglog migrate 007 first)
  aglog migrate list                             registry vs applied migrations
  aglog migrate <id> [--dry-run]                 apply (or preview) one schema migration
                                               (007/008 accept
                                               --accept-migrated-state to record
                                               an already-migrated schema; 008
                                               also accepts --harness
                                               Actor/<id>=<name>)
  aglog session start --actor A --project P [flags]
                                               [--model M] [--provider P]
                                               [--provider-endpoint E]
                                               [--provider-kind K]
                                               [--reasoning-level R]
                                               [--harness H]
  aglog session end
  aglog usage add --provider P --model M [--session id] [--activity id]
                  [--reasoning-level R] [--at RFC3339]
                  [--provider-endpoint E] [--provider-kind K]
                  [--telemetry path|-]
                                               upsert Provider/Model and append
                                               ONE per-use ModelUsage (never
                                               modifies Session.model/provider)
  aglog log --kind K --summary S [--detail F|-] [--mentions a,b] [--artifacts p,...]
            [--locator L,...] [--path alias] [--references id,...]
            [--related-to id,...] [--part-of id] [--session id]
            [--actor name[:type]] (repeatable) [--at RFC3339]
  aglog artifact add --kind K --locator L [--path alias] [--label L]
                     [--properties <file|->] [--at RFC3339]
                                               upsert one external-object
                                               Artifact by locator (prints
                                               its id); no --project/
                                               --session — visibility is
                                               link-derived (log/link)
  aglog know "statement" [--about a,b] [--detail F|-] [--supersedes id] [--in id]
                     [--references id,...] [--at RFC3339]
  aglog link <subject-id> <predicate> <object-id>
                                                  add one edge (parent is the
                                                  single-valued hierarchy rel:
                                                  Session→Session delegation
                                                  and Concept→Concept, 009)
  aglog project merge --from <slug> --into <slug> [--dry-run]
                                                 absorb one project into another:
                                                 re-home sessions + co_mention,
                                                 union repositories, record the
                                                 old name in names history, delete
                                                 the old node (ONE atomic commit)
  aglog project rename --project <slug> --name <new-name>
                                                 move the display label (the id is
                                                 the identity and never changes);
                                                 the old name lands in names history
  aglog actor identity --actor A --handle H [--context C]
                                                 declare one identity handle (github
                                                 login, local username, PennKey,
                                                 model name, ...) for an existing
                                                 actor — ANY known handle then
                                                 resolves writes to the same node
  aglog actor adopt --owner <human>             adopt every tenant-less agent
                                                 actor to the designated human
                                                 (the migration-006 adoption as a
                                                 re-runnable operator command)
  aglog actor remint --from Actor/<slug>
                                                 --to Actor/<owner-slug>/<agent-slug>
                                                 [--dry-run]  re-mint one agent
                                                 actor to the owner-qualified id
                                                 (a re-run with the target
                                                 already existing as the
                                                 same-slug actor of the same
                                                 type under the same owner
                                                 repairs a reborn bare
                                                 actor: re-point + delete,
                                                 target untouched except
                                                 filling an empty
                                                 operated_by);
                                                 external references and old
                                                 commit-pinned reads retain the
                                                 old id (MCP tool: aglog_actor_remint)
  aglog harness rm <AgentHarness/name> [--dry-run]
                                                 delete an orphaned AgentHarness
                                                 (refuses if any Actor.instance_of
                                                 references it; MCP tool:
                                                 aglog_harness_rm)
  aglog backfill-comentions [--dry-run]           re-derive Project↔Project co_mention edges
                                                 from historical mentions (idempotent)
  aglog context "query" [--count N]
  aglog review [--days N]
  aglog workstream [--project P] [--days N]
  aglog graph [--days N]
  aglog serve [--port 8787] [--token SECRET] [--unix-socket PATH]
                                                  unix socket replaces
                                                  loopback TCP (0600, dir 0700)
  aglog mcp                                      MCP stdio server (tools:
                                                 aglog_query, aglog_log,
                                                 aglog_know, aglog_artifact,
                                                 aglog_link, aglog_session,
                                                 aglog_usage, aglog_actor_remint,
                                                 aglog_harness_rm)

Explicit timestamps (--at RFC3339, UTC-normalized to whole seconds):
  log stamps the Activity and any artifacts it creates; know stamps the
  Knowledge it creates. For seeded log/know, --at is a CREATION-TIME
  ASSERTION: replaying the same seed is a first-write-wins no-op and NEVER
  rewrites the stored at. artifact add --at intentionally replaces at on an
  existing Artifact upsert; omitting it preserves the stored at.
  MCP parity: aglog_log, aglog_know and aglog_artifact accept the same
  optional at RFC3339 string with identical validation and write semantics.

Model/provider telemetry (legacy vs derived):
  session start --model/--provider maintain the legacy Session strings.
  The derived graph records are Provider/Model/AgentHarness nodes plus
  per-use ModelUsage records. --provider alone upserts Provider; --model
  without --provider stays legacy-only because Model requires a provider;
  both upsert Provider/Model and create one session-level ModelUsage at
  Session.started_at. --reasoning-level requires both --model and
  --provider. --harness is valid only for non-human actors, sets/updates
  Actor.instance_of, and is derived from the last actor-id segment for an
  agent/automation without one. usage add appends additional per-use
  ModelUsage records and never modifies the legacy Session strings.
  Provider endpoints are trimmed, must be absolute http/https with a
  non-empty host, and reject userinfo/query/fragment.

Env: AGLOG_URL AGLOG_USER AGLOG_KEY AGLOG_ACCOUNT AGLOG_DB
      AGLOG_ADOPT_OWNER (optional, migration 006: adopt tenant-less agents
      to this human at migrate time)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = internal.CmdInit(os.Args[2:])
	case "migrate":
		err = internal.CmdMigrate(os.Args[2:])
	case "session":
		err = internal.CmdSession(os.Args[2:])
	case "usage":
		err = internal.CmdUsage(os.Args[2:])
	case "log":
		err = internal.CmdLog(os.Args[2:])
	case "artifact":
		err = internal.CmdArtifact(os.Args[2:])
	case "know":
		err = internal.CmdKnow(os.Args[2:])
	case "link":
		err = internal.CmdLink(os.Args[2:])
	case "project":
		err = internal.CmdProject(os.Args[2:])
	case "actor":
		err = internal.CmdActor(os.Args[2:])
	case "harness":
		err = internal.CmdHarness(os.Args[2:])
	case "backfill-comentions":
		err = internal.CmdBackfillComentions(os.Args[2:])
	case "context":
		err = internal.CmdContext(os.Args[2:])
	case "review":
		err = internal.CmdReview(os.Args[2:])
	case "workstream":
		err = internal.CmdWorkstream(os.Args[2:])
	case "graph":
		err = internal.CmdGraph(os.Args[2:])
	case "serve":
		err = internal.CmdServe(os.Args[2:])
	case "mcp":
		err = internal.CmdMCP(os.Args[2:])
	// Remaining dispatch lines are uncommented as each command lands
	// (Tasks 13-18), keeping main green at every commit.
	default:
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "aglog: "+err.Error())
		os.Exit(1)
	}
}
