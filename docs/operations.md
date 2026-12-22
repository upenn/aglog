# Operations runbook

Operator procedures for the live `admin/agentlog` TerminusDB instance behind
`aglog`. Commands are copy-pasteable from the macOS host shell; HTTP examples
target `http://127.0.0.1:6363` with local-dev credentials `admin:root` (the
compose port mapping binds 127.0.0.1 only — these credentials are not safe
anywhere wider).

Provenance: procedures marked **TESTED** were executed against the live
system; primary sources are the snapshot manifests at
`aglog-data/snapshots/*/manifest.md` (2026-12-01), the `terminusdb` ops skill,
and live system state (re-verified 2026-12-02). Anything written against an
approved-but-unlanded task is marked **DRAFT**. Companion document:
[`commit-cadence.md`](commit-cadence.md) — write batching + history
compaction, draft until Tasks 18h/18i land.

Contents: §1 podman machine · §2 storage, snapshots, restore · §3 dev-clone
drill · §4 backup-recovery gotchas · §5 server wedge · §6 migrations +
upgrades · §7 aglog serve timeouts · §8 test instances (:6364 + named).

## 1. Podman machine

TerminusDB runs under podman on a macOS VM (`podman-machine-default`,
libkrun). Current shape (verified 2026-12-02 via `podman machine inspect`):
8 CPUs, 8192 MiB memory, 100 GiB disk, user-mode networking on. The 8 GiB is
deliberate: the earlier 4 GiB machine thrashed mid-suite at ~2.9 GB under
full test-suite churn; 8 GiB is the approved fix and has held.

### Mounts: init-time-only, `-v` replaces defaults

Machine mounts cannot be changed after creation (`podman machine set` has no
mount support), and `podman machine init -v` **replaces** the flag's defaults
rather than appending — every default mount you want to keep must be
re-specified alongside any addition. Podman's `-v` defaults (verbatim from
`podman machine init --help`): `/Users:/Users`, `/private:/private`,
`/var/folders:/var/folders`, `/Users/hermes/.config/containers:/etc/containers`.

The aglog machine carries **five** mounts: those four defaults **plus**
`/Volumes/Development` — the durable database bind lives under it, so a
machine without that mount has no durable storage. `--user-mode-networking`
is load-bearing: the published port (127.0.0.1:6363) depends on it.

```bash
podman machine init \
  --cpus 8 --memory 8192 --disk-size 100 \
  --user-mode-networking \
  -v /Users:/Users \
  -v /private:/private \
  -v /var/folders:/var/folders \
  -v /Users/hermes/.config/containers:/etc/containers \
  -v /Volumes/Development:/Volumes/Development
```

**TESTED**: this is the machine created 2026-12-01 — the flag set is recorded
in the ops log, and the five-mount list above was read back verbatim from the
machine's own config JSON
(`~/.config/containers/podman/machine/libkrun/podman-machine-default.json`)
plus `podman machine init --help` on 2026-12-02. Storage on the host bind
survived the recreation; baseline counts and hybrid search verified
identical post-migration.

Recreating the machine is a quiet-window operation (`podman machine rm`
destroys anything stored inside the VM's own disk image; the host bind
survives — §2):

```bash
cd /Volumes/Development/hermes-rw/aglog
podman compose down
podman machine rm podman-machine-default
podman machine init --cpus 8 --memory 8192 --disk-size 100 --user-mode-networking \
  -v /Users:/Users -v /private:/private -v /var/folders:/var/folders \
  -v /Users/hermes/.config/containers:/etc/containers \
  -v /Volumes/Development:/Volumes/Development
podman machine start
podman compose up -d
curl -su admin:root -o /dev/null -w '%{http_code}\n' http://127.0.0.1:6363/api/info   # → 200
```

## 2. Durable storage, snapshots, restore

### 2.1 Storage layout

`docker-compose.yml` (repo root) bind-mounts the database onto the host
filesystem, itself shared into the VM by the `/Volumes/Development` virtiofs
mount:

```
/Volumes/Development/hermes-rw/aglog-data/terminusdb  ↔  /app/terminusdb/storage
```

Contents: `db/` (the database — content-addressed storage units plus rollup
layers; see [`commit-cadence.md`](commit-cadence.md) for the growth model) and
`vectorlink/` (the vector index store; measured 6.6 MB against 667 MB of `db/`
on 2026-12-01 — the disk mass is commit layers, not the index). Being a host
bind, data survives container restarts and `podman machine rm` alike; a
podman *named volume* would live inside the VM's disk image and die with the
machine — that is why the bind exists.

Two compose env vars are load-bearing (12.1.0-rc3 image quirks, probed):

- `TERMINUSDB_STORE=/app/terminusdb/storage` — the rc3 image does not export
  it (contrary to its release notes); without it serve fails with `store
  directory '/root/.terminusdb/db' does not exist`.
- `TERMINUSDB_INDEXER_BACKEND=vectorlink` plus the `VECTORLINK_*` block — the
  indexer embeds every indexed document at commit time via the host Ollama
  endpoint (`host.containers.internal:11434`). Embedding params lock into
  the vectorlink store at first init; switching providers later means
  deleting `storage/vectorlink` and reindexing.

### 2.2 Snapshot policy

**Cold copies only — the container must be STOPPED.** A container-stopped
`cp -a` of the bind dir is itself the complete, portable snapshot (the form
proven to survive machine migrations). Never copy a live database.

Layout: `aglog-data/snapshots/<date>_<label>/` holding `storage/` (the cold
copy) and `manifest.md` (repo hash, node/link counts, schema + migration
state, size, restore + drill results — copy the format from the existing
manifests).

Existing baselines (**TESTED**):

| Snapshot | Live state pinned | Size |
|---|---|---|
| `2026-12-02_post-fresh-store` (snapshots/) | aglog @ `613d112`; 246 nodes / 502 links; 141-commit compacted history; **the current baseline** | 7.5 MB |

Historical baselines are **held in `../../archive/`** (per the user
directive, 2026-12-02) with their own README + restore instructions:
`2026-12-01_pre-actor-migration` (454 MB, 196/393),
`2026-12-01_post-actor-migration` (673 MB, 200/407),
`2026-12-02_pre-compaction-swap` (1.0 GB, 241/490 — the restore point that
was actually exercised during the swap incident),
`2026-12-02_post-compaction` (1.0 GB, 241/490, compacted history on the old
chunk mass), and `2026-12-02_pre-fresh-store` (1.0 GB, 246/502 — the held
old-state copy from the fresh-store cycle). Prune from the oldest forward
when comfortable.

Take a new snapshot **before any live migration or history compaction**, and
again after a successful one — the post-run snapshot becomes the new
baseline. Both existing snapshots exist for exactly this reason (pre/post
Actor migration).

```bash
cd /Volumes/Development/hermes-rw
podman stop terminusdb                      # container STOPPED (podman compose down also works)
DATE=$(date +%F); LABEL=<label>             # e.g. LABEL=pre-actor-migration
mkdir -p "aglog-data/snapshots/${DATE}_${LABEL}"
cp -a aglog-data/terminusdb "aglog-data/snapshots/${DATE}_${LABEL}/storage"
podman start terminusdb
# then write manifest.md next to storage/
```

### 2.3 Restore

**TESTED** (pre-migration manifest; the restore-target state was re-verified
by counts at snapshot time — 196 nodes / 393 links on the pre-actor
baseline):

```bash
cd /Volumes/Development/hermes-rw
podman stop terminusdb
mv aglog-data/terminusdb aglog-data/terminusdb.pre-restore    # keep the bad state aside
cp -a aglog-data/snapshots/<label>/storage aglog-data/terminusdb
podman start terminusdb
until [ "$(curl -su admin:root -o /dev/null -w '%{http_code}' http://127.0.0.1:6363/api/info)" = "200" ]; do sleep 2; done
aglog graph | python3 -c 'import json,sys; g=json.load(sys.stdin); print(len(g["nodes"]), "nodes,", len(g["links"]), "links")'
# → must equal the snapshot manifest's pinned counts
```

Equivalent alternative: point the compose bind at the snapshot's `storage/`
and `podman compose up -d` — same rule either way: restart, then verify
counts.

## 3. Dev-clone drill

For disposable dev copies of the live DB (rehearsing a migration, probing).
**TESTED 2026-12-01** — clone `api:success`, 197 documents readable on the
copy, drop clean. Commands verbatim from the pre-migration manifest:

```bash
# clone the live DB to a dev copy (Authorization-Remote is REQUIRED, even for
# localhost sources — "No remote authorization supplied" otherwise; include
# comment per the docs example — a review probe saw RequiredFieldsMissing
# without it):
curl -u admin:root -X POST http://127.0.0.1:6363/api/clone/admin/agentlog-migration-dev \
  -H 'Content-Type: application/json' \
  -H "Authorization-Remote: Basic $(printf 'admin:root' | base64)" \
  -d '{"remote_url": "http://127.0.0.1:6363/admin/agentlog",
       "label": "agentlog migration dev", "comment": "migration development copy"}'
# drop it after the dev session (server must end canonical: [admin/agentlog]):
curl -u admin:root -X DELETE 'http://127.0.0.1:6363/api/db/admin/agentlog-migration-dev'
```

Rules:

- `Authorization-Remote` is required even for localhost sources; `comment`
  is included per the docs example (a review probe saw
  `RequiredFieldsMissing` without it, though label-only clones have also
  succeeded — include it).
- Verify documents on the copy before relying on it (read a few, check
  counts).
- Re-create the clone per dev session and **drop it when done** — dev clones
  are ordinary databases that outlive the session that made them, and the
  server must end canonical `[admin/agentlog]` (the acceptance run asserts
  the DB list).

## 4. Backup-recovery gotchas

1. **`curl` exits 0 on HTTP 400/409** — transport success is not request
   success. Gate on the parsed response body (`api:...` status) or on
   `-w '%{http_code}'`; never branch on curl's exit code alone. This bit
   twice in one day as silent DELETE failures (**TESTED** — pre-migration
   manifest).
2. **`api:DatabaseNotFinalized` → `?force=true`.** A DB interrupted
   mid-creation (server crash/OOM/wedge) refuses plain `DELETE` with HTTP 400
   `api:DatabaseNotFinalized`; appending `?force=true` deletes it. Six leaked
   suite DBs were cleaned this way on 2026-12-01 (**TESTED** — pre-migration
   manifest). A test harness exiting via `os.Exit` bypasses cleanup hooks and
   leaks per-run DBs — sweep after any mid-suite crash or wedge.

Sweep procedure:

```bash
curl -su admin:root http://127.0.0.1:6363/api/db/admin
# anything other than admin/agentlog is a leak. For each leaked <db>:
curl -su admin:root -X DELETE 'http://127.0.0.1:6363/api/db/admin/<db>'
# if the response body reports api:DatabaseNotFinalized (HTTP 400), re-issue with force:
curl -su admin:root -X DELETE 'http://127.0.0.1:6363/api/db/admin/<db>?force=true'
# confirm the server ends canonical: [admin/agentlog]
```

## 5. The server wedge

**Symptom.** A test suite (or any burst workload) whose early tests pass and
whose tail then fails en masse with `context deadline exceeded` / `not
reachable` — the server wedged under load: tens of throwaway-DB creations per
run, each with schema apply + indexer embedding. This is **not** a code
regression: do not debug code that passed on the previous run. Chronic during
Phases 4b/4c (roughly every other full-suite run).

**Recovery runbook** (**TESTED** — the sequence that cleared every
occurrence):

```bash
podman restart terminusdb
# wait for readiness before touching anything:
until [ "$(curl -su admin:root -o /dev/null -w '%{http_code}' http://127.0.0.1:6363/api/info)" = "200" ]; do sleep 2; done
# sweep the leaked suite DBs (§4), then re-run the suite
```

**Root cause (found 2026-12-02 — supersedes the earlier indexer hypothesis).**
The wedge is **not the TerminusDB server**: it is VM-layer connection-path
degradation in the podman machine. Evidence chain: identical consecutive
`/api/info` probes from the host flapped `200 in 13ms → 10s timeout → 200 in
13ms` while the container itself idled at ~12% CPU and the VM process
(krunkit) burned a sustained ~126% cputime (measured by delta: ~37.8s of CPU
per 30s wall, machine-restart-persistent while the container was idle).
Container restarts clear the in-memory queue and help briefly — the request
path degrades again within one suite run. **A full podman machine restart
clears it** (TESTED: immediately after `podman machine stop && podman machine
start`, probes went 6/6 clean and the full suite passed ×2 back-to-back).

**2026-12-03 refinements (post-reboot recurrence + server-side signature).**
A host reboot cleared the stale state but the wedge returned within the hour
under load — so machine restart is a **temporary clear, not a cure**; the
trigger is load, not accumulated host state. Three new facts:

- **Server-side stall signature.** The wedged instance's own log shows the
  stall: `[ERROR] Client disconnected, signalled worker thread worker_14 for
  pipe FD 68 (request POST-/api/db/admin/<db>-<n>)` arriving **minutes**
  after the client already hung up, while indexer threads keep cycling
  healthily. Main request workers stall; the vectorlink indexer does not.
  If that line appears with a minutes-late timestamp, the request stalled
  server-side (not just in the VM network path).
- **Fresh-instance idle burn — ROOT CAUSE FOUND (2026-12-03, profiled).**
  A brand-new vectorlink rc3 container with zero DBs idles at **~50% guest
  CPU** (the "auto-optimize" banner was a red herring — all Prolog threads
  idle at 0.0%). The burn is the Rust handoff poller: rc3's
  `handoff_poller_loop` watches `storage/vectorlink/index_tasks` with
  inotify, but its own `claim_pending` scan opens the watched directory,
  which emits `IN_OPEN|IN_ISDIR`, which wakes another scan — a self-
  triggering loop at ~1,500 directory scans/s (~77k syscalls/10s; two tokio
  workers + the notify inotify thread carry it), forever, even with zero
  DBs. It amplifies to **~1.5 host-side krunkit cores** through the I/O
  emulation path (stopping the empty test container dropped krunkit 308% →
  141%). The live instance runs the same loop, throttled to ~10.5% by the
  virtio-fs FUSE round trips — that is the live idle baseline's origin.
  **Fixed upstream by `6ab1bf4b65`** (2026-11-18, "Stop the handoff poller
  re-waking on its own directory scans") — shipped in **v12.1.0-rc4/rc5**;
  rc3's `TERMINUSDB_INDEXER_HANDOFF_POLL_SECS` does NOT mitigate (the self-
  wake bypasses the interval). Measured on v12.1.0-rc5 (test instance):
  idle **1.1–1.5%**, vectorlink functional (live cluster/search/migration
  smokes green). rc3-for-searchless-instances alternative:
  `TERMINUSDB_INDEXER_BACKEND=none` (search endpoints then 400 honestly).
- **The test instance isolates the blast radius (live-fire proof).** During
  a full test-instance wedge (suite timeouts en masse on :6364), the live
  stack answered `/graph` in 96 ms and the user's app never noticed. Run
  suites via `tools/testenv run` (§8) — a wedged test instance restarts
  with `podman restart terminusdb-test` and costs nothing.

**Quiet-envelope rule.** Every green full-suite run to date was on a quiet
host; every wedge occurred with concurrent host load (Tart image pull,
post-boot indexing storm, another suite). Treat host quiet as a precondition
for verification runs, not a nicety.

**Recovery runbook, in escalation order:**

```bash
# 1. Container restart (clears the brief version — try first):
podman restart terminusdb
until [ "$(curl -su admin:root -o /dev/null -w '%{http_code}' http://127.0.0.1:6363/api/info)" = "200" ]; do sleep 2; done
# sweep the leaked suite DBs (§4), then re-run the suite

# 2. If it wedges again within one run — MACHINE restart (the actual fix,
#    TESTED 2026-12-02; data is safe: all durable state lives on host-side
#    bind mounts):
podman machine stop && podman machine start
podman ps | grep -q terminusdb || podman start terminusdb
until [ "$(curl -su admin:root -o /dev/null -w '%{http_code}' http://127.0.0.1:6363/api/info)" = "200" ]; do sleep 2; done
# sweep leaked DBs (§4), re-run
```

**Diagnostic that distinguishes server-vs-path** (use before escalating):
three identical quick probes — flapping fast/slow/fast with the container
idle means the VM path, not the server:

```bash
for i in 1 2 3; do curl -su admin:root -o /dev/null -m 10 \
  -w "probe $i: %{http_code} in %{time_total}s\n" http://127.0.0.1:6363/api/info; done
```

**Prevention.** Before a verification-grade suite run, run the flapping probe;
if it shows any hang, machine-restart first. The residual VM CPU burn
(~126% with an idle container, survives machine restarts) is a known
open anomaly — it does not affect request latency when the path is healthy,
but it is worth a podman/libkrun issue report if it persists.

## 6. Migrations & upgrades

### 6.1 Migration commands

```
aglog migrate list              # registry vs applied migrations
aglog migrate <id> [--dry-run]  # apply (or preview) one schema migration
# 007 crash-resume (already-007 schema, no MigrationRecord/007):
aglog migrate 007 --accept-migrated-state
```

Live example (**TESTED 2026-12-02**, post-Actor baseline):

```
001  applied    agent-to-actor: MoveClass Agent→Actor, Actor.actor_type (default agent), Session.agent→Session.actor; bootstraps MigrationRecord
002  applied    activity-actors: Activity.actors Set<Actor> (native schema op) + WOQL join backfill (actors = session's actor)
```

- `--dry-run` prints the engine's `instance_operations`/`schema_operations`
  counts plus the complete post-migration schema and writes nothing — use it
  as the rehearsal gate: for a pure native-op migration (005) the returned
  schema must equal `SchemaDocs()` exactly; migration 003's client-side
  simulation returns the canonical schema AS OF 003 (its class-doc PUT prunes
  properties whose class a later migration brings — since 005,
  `Project.names`/`NameEntry` are 005's to add — so the full-head equality is
  pinned by init ≡ migrate-to-head instead).
- Applied migrations are recorded natively in the commit log (the
  `ValidCommit` migration field) — the commit log IS the migration ledger.
- **007 resume honesty (`--accept-migrated-state`).** If the schema is
  already at 007 but `MigrationRecord/007` is absent, the native migration
  landed while the record did not (a crash between apply and record). The
  pre-migration locator snapshot is then unavailable, so locator
  preservation cannot be proven — the default `aglog migrate 007` REFUSES
  to auto-record rather than comparing the current state to itself. After
  inspecting the Artifacts, `aglog migrate 007 --accept-migrated-state`
  records the migration using only the checks that are still possible:
  canonical 007 schema, no legacy `path`, and a locator on every Artifact.
  It never substitutes for the normal pre/post locator verification.
- Migrations apply through the engine's native `POST /api/migration` surface
  in one atomic commit; a migration spanning several commits writes its
  `MigrationRecord` only after all steps succeed (a partial failure re-applies
  as a no-op on the completed steps). Released migrations are append-only —
  fixes land as new migrations.

### 6.2 Version-skew guard

`aglog init` against a DB whose schema still contains the retired `Agent`
class (the pre-migration signature) REFUSES with "run aglog migrate first" —
it never PUTs new-schema classes onto unmigrated data. The guard catches the
forward direction only; the reverse direction is closed by the upgrade rules
below.

### 6.3 Upgrade rules (normative)

The README's *Upgrading* section carries the compact form; these are the
operational statements.

1. **`make install` after pulling.** A stale installed binary silently
   rejects new flags and whitelists with usage or `predicate_not_allowed`
   errors that look like bugs in the current code.
2. **End active sessions before upgrading** (or restart the session right
   after) — a pre-actor state file (legacy `agent` field) is only bridged
   with a warning.
3. **Never run an old binary's `aglog init` against a migrated DB.** It exits
   0 and silently re-adds the retired `Agent` class, corrupting the schema/
   data agreement — the version-skew guard only catches the forward
   direction. Reverse-skew damage is the reason rule 1 exists.
4. **Restart the gateway (and any long-lived `aglog mcp` client) after
   `make install`.** A swapped on-disk binary does not reach processes
   already running: a stale MCP server keeps the OLD code until re-spawned
   and writes pre-upgrade semantics against the migrated DB. Proven
   2026-12-10: a pre-008 `aglog mcp` process (spawned before the 008
   install) re-created a re-minted bare legacy actor via session start,
   silently bypassing the bare-agent guard that only exists in the new
   binary; the gateway restart that followed the upgrade is what cured it.
   Check process age against install time with
   `ps -axo lstart=,command= | grep 'aglog mcp'`.

### 6.4 Pre-migration discipline (any schema change to the live DB)

1. **Snapshot first** (§2.2) — cold, container stopped.
2. **Rehearse on a dev clone** (§3): apply + full verification gates on the
   clone; the `--dry-run` schema is a gate input (must equal `SchemaDocs()`).
3. **Live run only on explicit user go**; log the run to the graph with its
   outcome.
4. **Snapshot again as the new baseline** (§2.2) and verify counts post-run.

**TESTED end-to-end for the Actor migration (2026-12-01)**: pre snapshot →
clone rehearsal (review-verified, zero information loss) → live `migrate
001` + `002` (all gates passed on the live DB: 200 nodes / 407 links in
place, sessions rewired 1:1, 54/54 activities attributed, review output
byte-identical, reindex complete, context smoke green) → post snapshot as
the new baseline.

**TESTED for an IMAGE upgrade (2026-12-03, rc3 → rc5)**: the same
discipline with the rehearsal meaning "the real data on the new image" —
cold pre-snapshot (418 MB) → cross-server clone of the live DB onto the
rc5 test instance (`POST /api/clone` with `remote_url` INCLUDING the
source path `/admin/agentlog` + `label` + `comment`; force `/api/index`)
→ gates on the clone (graph 378/797 exact, review byte-identical,
migrations 001-004, real-data search smoke) → compose bump + container
recreate → identical gates on live → daemon restart + end-to-end daemon
probes → post snapshot as the new baseline. Live idle CPU 10.5% → ~6%
(the rc3 handoff-poller self-wake, §5, was the upgrade's driver).
rc5 quirk observed: the `RequiredFieldsMissing` error body arrives
TRUNCATED mid-JSON on the clone path — do not parse it, fix the payload.

## 7. `aglog serve` timeouts

The Desktop API server (`aglog serve`) runs with `ReadHeaderTimeout` 5s /
`ReadTimeout` 10s / `IdleTimeout` 60s / `WriteTimeout` **120s**
(`internal/serve.go`).

The write timeout bounds the WHOLE handler + response write, so it is also
the ceiling on legitimate compute time for a read handler. It was raised
30s → 120s on 2026-12-02 after a live incident (**TESTED**): `GET
/api/v1/cluster` against `admin/agentlog` (~99 embedded docs) computed for
~54–57s server-side, but the 30s deadline — set when the request arrived —
had already expired, so the response write was silently killed mid-flight:
the client saw `curl: (52) Empty reply from server`, HTTP 000, zero
response bytes, while the daemon stayed healthy (subsequent `/graph`
calls fine). A completed handler whose response cannot be delivered is the
worst failure mode: no error envelope, no log line, no client-side retry
hint.

Reads stay tight (request bodies are tiny — the only body in the API is
the `/link` POST); the generous budget belongs to compute-heavy GETs on
large graphs. `/cluster` itself no longer needs it (it now fetches the
stored embedding vectors in bulk and computes distances locally — ~1.3s
measured against the live DB, was ~54s), but any slow-but-legitimate
handler now either completes inside 120s or fails with a real RST that is
at least attributable, instead of a guaranteed mid-flight reset at 30s.

### Unix-domain socket listener

`aglog serve --unix-socket PATH` serves the same API on a unix-domain
socket instead of loopback TCP; `--port` and `--unix-socket` are mutually
exclusive. The socket is 0600; parent directories the server creates are
0700 (a pre-existing directory keeps its mode). A stale socket from a
killed server is replaced at startup; a live socket is refused (never
unlinked out from under its owner); a non-socket file at PATH is refused
and left untouched. Paths are capped at 103 bytes (the macOS/BSD
`sun_path` limit; Linux allows 107) — longer paths fail with an explicit
error instead of `bind: invalid argument`.

**TESTED** (2026-12-16, scratch socket, live DB read): authed
`GET /api/v1/meta` over the socket → 200, unauthenticated → 401, SIGTERM
left a stale socket that the next start replaced and served from.

    aglog serve --unix-socket /Users/you/Library/Application\ Support/aglog/aglog.sock

The shell expands `~`; supervisors should pass an absolute path.

**Bearer-token sources.** `aglog serve` accepts its token from
`--token-file PATH` (recommended: the file holds the raw token only,
stray trailing line terminators — any mix of CR and LF characters — are
trimmed, keep it 0600), an
explicit `--token
SECRET`, or the `AGLOG_TOKEN` environment variable, in that precedence.
`--token` and `--token-file` are mutually exclusive; an explicit flag
overrides the environment. With none set, the API is unauthenticated
(loopback TCP or unix socket only). `--token "$(cat file)"` still puts
the secret in argv, where local process listings expose it; prefer
`--token-file` for supervised or long-running daemons.

**TESTED** (2026-12-16): `--token-file` (trailing line terminators trimmed) and
`AGLOG_TOKEN` both authenticate (200); absent/wrong credentials → 401;
`--token` + `--token-file` is refused.

## 8. Test instances (:6364 + named) — the separation directive

Suites never run against the dogfood stack. **TESTED** (2026-12-03,
end-to-end with a known-name DB): the default test-only instance lives at
`127.0.0.1:6364` (compose service `terminusdb-test`, same image + vectorlink
env, **ephemeral container-local storage** — throwaway DBs must not grow
the durable bind), managed by `tools/testenv`:

- `tools/testenv up` — start + wait for health (30 × 1s polls)
- `tools/testenv down` — stop (storage persists until the container is removed)
- `tools/testenv down --rm` — stop + remove the selected container
- `tools/testenv status` — live health + every managed test instance + DB inventory
- `tools/testenv run CMD…` — ensure the selected instance is up, then run with
  `AGLOG_URL` pointing at it (e.g. `tools/testenv run go test ./...`)

No-argument commands keep the original single-instance behavior:
`tools/testenv up|down|status|run` always manages `terminusdb-test` on
`127.0.0.1:6364`.

The mechanism is the config layer, not test-code changes: every live test
builds its client from `LoadConfig()`, which reads `AGLOG_URL` (default
`127.0.0.1:6363`). Unreachable test instance → live tests **skip** with
"TerminusDB not reachable at …" (probe the port before assuming a wedge).
A DB named via `AGLOG_DB` lands only on the instance `AGLOG_URL` names —
verified by creating a known-name DB and asserting it absent from the
live instance. The dogfood daemon (:8787) and live DB are untouched by
suite churn; a wedged test instance restarts without touching the live
container (`podman restart terminusdb-test`).

### 8.1 Independent instances for parallel suites

Select a named instance (and optionally its port) before the command:

```sh
tools/testenv --instance review-a up                 # derived port
tools/testenv --instance review-b --port 24501 up     # explicit port
tools/testenv --instance review-a run go test ./...   # AGLOG_URL=:derived
tools/testenv status                                  # all test instances
tools/testenv --instance review-a down                # stop, keep storage
tools/testenv --instance review-a down --rm           # stop + remove
```

Environment equivalents are `AGLOG_TEST_INSTANCE=NAME` and
`AGLOG_TEST_PORT=PORT`; CLI flags take precedence. `AGLOG_TEST_PORT` requires
an instance (setting it to 6364 without one is accepted as the unchanged
default). Instance names are 1-48 lowercase alphanumerics/hyphens, starting
and ending alphanumeric. Every named container is `terminusdb-test-NAME`;
`terminusdb-test-NAME` can never be the live `terminusdb` container.

Named instances use the same `terminusdb/terminusdb-server:v12.1.0-rc5`
image and the same TerminusDB/vectorlink environment as the compose test
service, with no host volume (container-local ephemeral storage). `down`
keeps the stopped container's writable layer; `down --rm` discards it.

Two suites can therefore run concurrently without sharing a backend:

```sh
tools/testenv --instance suite-a --port 24101 run go test ./... >/tmp/suite-a.log 2>&1 &
a=$!
tools/testenv --instance suite-b --port 24102 run go test ./... >/tmp/suite-b.log 2>&1 &
b=$!
wait "$a"; wait "$b"
tools/testenv --instance suite-a down --rm
tools/testenv --instance suite-b down --rm
```

Use a distinct instance name per concurrent suite. Reusing one name means
sharing that backend, not creating another isolated copy.

### 8.2 Port and collision rules

- **Default:** `terminusdb-test` publishes `127.0.0.1:6364:6363` through the
  compose service. This is fixed; a `--port` other than 6364 without
  `--instance` is refused.
- **Named, automatic port:** `20000 + (cksum(NAME) % 20000)`, i.e. the
  deterministic range `20000-39999`. If any container publishes the candidate
  or a host listener uses it, testenv probes upward (wrapping at 39999) until
  it finds a port clear of both. The range excludes 6363 and 6364. Recreating
  a stopped-and-removed name reproduces the same port when the pool is
  unchanged.
- **Named, explicit port:** `--port PORT` / `AGLOG_TEST_PORT` must be in
  `1024-65535`; port **6363 is always refused** because it is the live
  TerminusDB listener. Explicit ports must be free of every other container
  publisher (running or stopped) and host listener — testenv refuses with a
  clear message instead of letting podman fail the bind. An existing instance
  keeps its recorded port when `--port` is omitted; changing it requires
  `down --rm` first.
- All test bindings are **127.0.0.1 only**. Named containers publish
  `127.0.0.1:PORT:6363`; the `:6363` on the right is the container-internal
  TerminusDB port, not a host binding. Host port 6363 is never bound.
- Port ownership is checked in three layers: managed test containers
  (including stopped ones), any other container publishing the candidate,
  and host TCP listeners (`lsof` when available, otherwise `ss`). Because
  Podman has no `publish` ps filter, the all-container check parses
  `podman ps -a --format '{{.Names}}\t{{.Ports}}'` and matches the published
  host port in the mapping list, including inclusive host port ranges
  (`127.0.0.1:24614-24616->6363-6365/tcp` matches candidate 24615) and
  IPv4/IPv6 forms. If neither `lsof` nor `ss` exists, the host listener
  check is skipped.
- Existing named containers must have a discoverable published port that is a
  canonical decimal in `1024-65535` and is not 6363. The port is derived from
  the container's real binding (`podman port`, or every configured binding for
  a stopped container), not from the `io.aglog.testenv.port` label. Every
  binding of container port 6363 is validated: any invalid or host-6363
  binding refuses, multiple distinct safe ports are refused as ambiguous,
  and repeated bindings of the same port over IPv4/IPv6 are accepted. A label
  with no publisher, a label that disagrees with the resulting single
  publisher, and malformed/out-of-range/live-port mappings are refused before
  any probe or `run` child command. Pre-label orphans under the
  `terminusdb-test-` prefix use their actual published port and are validated
  the same way. `status` skips unsafe/mismatched containers with a cleanup
  warning but still shows genuinely portless ones. Remove refused containers
  with `tools/testenv --instance NAME down --rm` (or `prune` when stopped);
  port validation does not block `down`, `down --rm`, or `prune`, so unsafe
  orphans remain cleanable.

### 8.3 Pool cap, status, and cleanup

At most **3 managed test instances** (default + named) may be running at
once. Starting a new or stopped instance above the cap is refused with a
message naming the cap and override:

```sh
AGLOG_TEST_MAX_INSTANCES=5 tools/testenv --instance review-c up
```

`AGLOG_TEST_MAX_INSTANCES` must be a positive integer. An instance that is
already running stays usable even if the cap has since been reached. The
cap is soft: simultaneous `up` races are not locked, so parallel workers
should still coordinate their instance count.

`tools/testenv status` prints live `:6363` health first, then the default
`:6364` test endpoint and every managed named instance (including stopped and
portless ones), followed by DB inventories. It is global: `--instance` does
not filter it, so use plain `tools/testenv status`. Portless managed named
containers appear with a `(no published port)` placeholder so the running
count used by the cap matches what status shows. A test container whose
published port is 6363 (or otherwise invalid) is never presented as a test
target; status skips it and prints a stderr warning with a cleanup command.
Non-test containers such as the live `terminusdb` container are excluded from
the managed list. Live inspection here is read-only HTTP health/inventory; no
lifecycle command targets the live container.

Only **running managed** containers are HTTP-probed. A stopped or absent
instance is reported as `down` / `(not running)` without sending `/api/info`
or `/api/db/admin`, so a stopped instance's configured port cannot direct
authenticated requests to an unrelated service that has since reused it.
The managed list requires `io.aglog.testenv=managed` with the instance label
implied by the container name (`default` for `terminusdb-test`, `NAME` for
`terminusdb-test-NAME`), or a genuinely unlabeled pre-label orphan under the
reserved prefix. Explicit non-managed labels and inconsistent instance
metadata are excluded from status, prune, cap, and managed-collision
accounting; the all-container publisher check still prevents port collisions.

Clean up workers so stopped containers do not accumulate:

- `tools/testenv --instance NAME down` — stop one instance
- `tools/testenv --instance NAME down --rm` — remove one instance
- `tools/testenv down --rm` — remove the default test container
- `tools/testenv prune` — remove every stopped managed test container;
  running instances and the live `terminusdb` container are left alone.
  `prune` is global: `--instance` and `AGLOG_TEST_INSTANCE` are rejected with
  an error instead of silently pruning every stopped managed container.

### 8.4 Self-test (no containers required)

`tools/testenv` needs POSIX shell utilities, `podman`, and `curl`.
`status`/`show` additionally need `python3` for DB inventory; host-listener
probing uses `lsof` when available, otherwise `ss`. The self-test puts fake
`podman`, `curl`, and `lsof` first in `PATH` and keeps state in a temporary
directory. It uses the real `python3` for `status`/`show`, but never invokes
the real container engine or network:

```sh
sh -n tools/testenv
sh -n tools/testenv-selftest
sh tools/testenv-selftest     # or: make test-testenv
```

Coverage: default command/compose compatibility, deterministic name/port
derivation (including collision probing), explicit ports and env equivalents,
managed-port collision refusal, host-listener and non-test-publisher
collisions (including inclusive host port ranges and IPv6), port/name
validation (including 6363), refusal of existing named/orphan containers with
missing/invalid/live ports, every-binding validation for running and stopped
containers (safe-first/6363-second, malformed-second, ambiguous distinct
ports, repeated IPv4/IPv6 ports), safe labels with no publisher or an actual
6363 publisher, label/actual port mismatches, IPv6 publisher parsing,
restarting a stopped instance from its configured binding, `run` refusing to
export or curl an unsafe endpoint, non-test and explicitly non-managed
container exclusion from status/prune/cap/collision, portless status/cap
accounting, default-inclusive cap + override, status probing only running
managed containers (never stopped/absent ports), `run`'s `AGLOG_URL`,
status/prune/`down --rm`, prune rejecting CLI/environment instance selection,
and assertions that no podman command targets `terminusdb` or publishes host
port 6363. `make test` runs this self-test before the Go suite.

## 9. Project identity & structure (migration 005)

### 9.1 The identity rule

A project node's id is its creation-time canonical slug (`Project/<slug>`,
casefold + separator collapse — `ProjectID`), minted once and NEVER
re-derived. `name` is the live display label; every PAST name lives in the
`names` set as a `NameEntry {name, valid_from, valid_to}` (closed intervals:
`valid_to` is always set on history entries; the current name never appears
in `names`). The aliases ARE the identity record — the commit log stays the
provenance ledger (merges/renames land as ordinary commits with author +
message; there is deliberately NO log-stitching).

The write path resolves a declared project name onto an existing node before
ever minting: canonical slug id, then a project whose CURRENT name matches,
then a names-history alias (`findProject`, shared by `EnsureProject` and the
write batch). So the same declared project NEVER mints a second node — even
after a rename or a merge, a session declared with the old name attaches to
the surviving node. A name that normalizes to an empty slug is refused
("a project needs at least one letter or digit").

### 9.2 The minthood rule (normative)

A **project** is a unit of workstream identity — something a review or
timeline is ABOUT. The corollaries, learned from the 13 duplicate
"built the aglog CLI" acceptance activities and the probe-DB sprawl:

- **Spikes and probes are ACTIVITIES, not projects.** A throwaway experiment
  (`tools/compact` probes, image-upgrade rehearsals, schema mechanics probes)
  logs as ordinary activities under its PARENT project, mentioning what it
  touched. It never mints a `Project/` node — that is how probe databases
  ended up as project-shaped sprawl in the first place.
- **Multi-repo is repositories, not projects.** One project spanning several
  repositories attaches them via `Project.repositories` (and per-artifact
  `--repo` at write time); a repository split NEVER forks the project.
- **Renames are updates, not forks.** `aglog project rename --project <slug>
  --name <new-name>` moves the label and records the closed name in `names`
  (one commit; the id never changes; renaming to the current name is a no-op).
- **Duplicates merge.** `aglog project merge --from <slug> --into <slug>
  [--dry-run]` absorbs one project into another in ONE atomic WOQL
  transaction: re-homes every session and every `co_mention` edge pointing at
  the absorbed node, unions `repositories` and `names` (no loss), records the
  absorbed project's name on the survivor as a closed-interval alias, and
  deletes the old node. TerminusDB's per-transaction referential integrity IS
  the delete gate — a reference the transaction did not re-home aborts the
  whole transaction (`api:WOQLSchemaCheckFailure`, witness
  `deleted_object_still_referenced`; probed live), so a merge can never
  dangle. Re-running a landed merge errors cleanly with `not found`
  (idempotent-safe). Run `--dry-run` first (it reports the counts per class
  and writes nothing), and rehearse merges with real-data weight the §6.3
  way — clone-rehearse on the test instance, gate, then run live.

### 9.3 Seed determinism (`--seed`)

Runtime writes stay UuidV7-honest (two identical summaries at different times
are two real activities). The SEED path — acceptance runs and fixtures —
passes `--seed` to `aglog log` / `aglog know`: the document id derives from
the event's identity (sha256-16 of kind, summary, sorted produced ids and
sorted mention ids, plus — only when the activity has `references` (e.g.
`log --seed --references id,...`) — a final component of the sorted
reference ids; the conditional component keeps pre-007 seed ids unchanged
— the `ArtifactID` convention), so re-playing the same
seed against the same database is a no-op (the same node, no duplicate).
This is the fix for the 14 identical acceptance activities in the live DB;
the live cleanup is a separate operator pass.

`--at` is a **creation-time assertion** for seeded writes: it is not part of
the seed identity, and replaying the same seed with a different `--at` never
rewrites the stored `at` (first write wins). For `log`, that includes the
Activity and any artifacts first created by the seeded write; an artifact
that already existed is never restamped by `log --at`. `artifact add --at` is
the intentional exception: on its upsert path it replaces the stored
`Artifact.at`, while omitting `--at` preserves it.

## 10. Actor identity & tenancy (migration 006)

### 10.1 The identity rule

Each actor may be known by more than one handle depending on the
development context — GitHub login, local username, PennKey, model name.
An actor's `name` is the display label; its `identities` set is the
**resolution surface**: one `IdentityEntry {handle, context?}` per handle
(UuidV7-keyed, deterministic id over actor + handle + context — the
`NameEntryID` convention; NO `valid_from`/`valid_to`: a handle is a
context-labeled alias, not a historical interval, and retiring one is a
delete edge, not an interval close).

The write path resolves a declared actor onto the existing node before ever
minting (`findActor`, shared by `EnsureActor`, the write batch, and every
`--actor` path — CLI and MCP alike), in this order:

1. exact `Actor/<id>` (any depth) — operator addressing, verbatim;
2. owner-qualified `owner/agent` — structural: `Actor/<owner-slug>/<agent-slug>`;
3. tenant-less slug id `Actor/<slug>`;
4. identity handles — ANY actor whose handle slugifies to the declared slug.

Case differences collapse through `Slugify`'s casefold: "Hermes" and
"hermes", "KJ4TBT" and "kj4tbt" are one declared name. A handle carried by
TWO DISTINCT actors is ambiguous — the write refuses listing both
candidates, before anything is recorded (the same actor carrying the same
handle in two contexts is fine: one node). A bare unknown name still refuses
(the type-segment rule: `--actor name:type` to mint). Declare handles with
`aglog actor identity --actor A --handle H [--context C]` — idempotent
(re-declaring the same handle in the same context writes nothing).

### 10.2 The tenancy rule (normative)

An agent runs in a human's context: "agent X of user A" is a DIFFERENT node
from "agent X of user B". `Actor.operated_by Optional<Actor>` points at the
human whose context the agent runs in, and the id encodes the tenancy:

- humans and tenant-less actors: `Actor/<slug>`;
- owned agents: `Actor/<owner-slug>/<agent-slug>` — derived from the OWNER
  NODE's id (never from the declared handle, so a handle-declared owner and
  a name-declared owner mint the SAME id).

The owner must EXIST (tenancy never implicitly mints a human — create it
first with `--actor <name>:human`) and must be `actor_type=human`. The
same-named agent under different owners upserts to different nodes; re-
declaring an owned agent (bare or typed, by name or handle) attaches to the
SAME node. A multi-segment name (`a/b/c`) is refused outright — it must
never slug-collapse into a tenant-less id. `/link`'s whitelist deliberately
does NOT include `operated_by`: tenancy is structural provenance minted with
the node or by adoption, not a curatable edge.

### 10.3 The adoption runbook (the live `Actor/hermes`)

The pre-tenancy world — every actor minted before migration 006, the
dogfood `Actor/hermes` among them — is tenant-less. Adoption is an EXPLICIT
operator move attaching `operated_by` to every tenant-less non-human actor
in ONE idempotent WOQL transaction; ids minted before 006 KEEP their legacy
shape (the node is the identity; tenancy rides the edge, never a re-mint).
Two entry points run the SAME state-checked step:

- at migrate time: `AGLOG_ADOPT_OWNER=<human> aglog migrate 006` (the
  adoption rides the migration; without the env var it is deferred — the
  schema and the record still land, init ≡ migrate-to-head holds);
- as a standalone, re-runnable command: `aglog actor adopt --owner <human>`
  (the rehearsal and repair vehicle; a re-run adopts nothing, errors
  nothing).

The owner resolves by any known handle and is created with explicit
`actor_type=human` when absent (never as agent — that would invert the
edge). The LIVE run follows §6.4's pre-migration discipline end to end:

1. cold pre-snapshot (§2.2);
2. clone rehearsal (§3): `AGLOG_ADOPT_OWNER=<human> aglog migrate 006` on
   the clone, then the gates — schema equals `SchemaDocs()`, the migration
   record present, `Actor/hermes` carries `operated_by`, `/graph` renders
   the `operated_by` node field and link, review output byte-identical;
3. live run only on explicit go, logged to the graph with its outcome;
4. post-run snapshot as the new baseline + count verification.

If the live run missed `AGLOG_ADOPT_OWNER`, the repair is exactly
`aglog actor adopt --owner <human>` — the same state-checked step, no
re-migration.
