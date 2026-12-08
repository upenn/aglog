package internal

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
)

// activityKinds is the fixed Activity kind vocabulary (alphabetical for
// deterministic error messages).
var activityKinds = []string{"decide", "document", "fix", "implement", "investigate", "verify"}

// activityOutcomes is the fixed Activity outcome vocabulary (alphabetical
// for deterministic error messages).
var activityOutcomes = []string{"blocked", "failed", "ok"}

// CmdLog records one Activity in the current (or --session) session.
func CmdLog(args []string) error {
	fs := flag.NewFlagSet("log", flag.ExitOnError)
	kind := fs.String("kind", "", "investigate|implement|verify|fix|decide|document (required)")
	summary := fs.String("summary", "", "one-line summary (required)")
	detail := fs.String("detail", "", "detail payload: file path, or - for stdin")
	mentions := fs.String("mentions", "", "comma-separated concept labels")
	artifacts := fs.String("artifacts", "", "comma-separated produced file paths")
	artifactLocators := fs.String("locator", "", "comma-separated artifact locators to mark produced (alias: --path)")
	artifactPathAlias := fs.String("path", "", "alias for --locator")
	artifactsKind := fs.String("artifact-kind", "", "kind for created artifacts (report|code|config|data or a namespaced external-object kind)")
	references := fs.String("references", "", "comma-separated Artifact ids this activity is about (external-object edges; validated to exist)")
	relatedTo := fs.String("related-to", "", "comma-separated related Activity ids")
	partOf := fs.String("part-of", "", "parent Activity id")
	sessionID := fs.String("session", "", "override session id (default: state file)")
	repo := fs.String("repo", "", "repository slug — attaches Artifact.repository to every artifact of this entry")
	outcome := fs.String("outcome", "", "ok|failed|blocked (structured result of this activity)")
	commit := fs.String("commit", "", "commit hash — pins the repo state as one artifact {path: hash, commit: hash}")
	at := fs.String("at", "", "explicit RFC3339 timestamp for the Activity and any artifacts created by this write (default: now; seeded replay preserves first at)")
	// --seed derives the Activity id from the event's IDENTITY (SeedActivityID)
	// instead of minting a fresh UuidV7: the fixture/acceptance path, where
	// re-playing the same event against the same database is an idempotent
	// no-op (the same seed input twice is the SAME node). Runtime writes stay
	// UuidV7-honest by default — two identical summaries at different times
	// are two real activities.
	seed := fs.Bool("seed", false, "deterministic id from the event identity (acceptance/fixture path; re-running the same seed is a no-op)")
	// --actor is repeatable (pair-work sets): name (pre-existing actor) or
	// name:type (may create a new actor with explicit provenance). Absent
	// resolves to [session.actor] at write time — every stored activity is
	// self-describing (Task 18g).
	var actorSpecs []string
	fs.Func("actor", "actor attribution, repeatable: name or name:type (type: "+allowedActorTypes()+")",
		func(s string) error {
			actorSpecs = append(actorSpecs, s)
			return nil
		})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *kind == "" || *summary == "" {
		return errors.New("log requires --kind and --summary")
	}
	if !slices.Contains(activityKinds, *kind) {
		return fmt.Errorf("unknown kind %q (allowed: %s)", *kind, strings.Join(activityKinds, ", "))
	}
	// --outcome: CLI whitelist, fail-before-DB (the --kind pattern);
	// absent = unset (the optional schema field stays absent).
	if *outcome != "" && !slices.Contains(activityOutcomes, *outcome) {
		return fmt.Errorf("unknown outcome %q (allowed: %s)", *outcome, strings.Join(activityOutcomes, ", "))
	}
	// --at: validate and normalize BEFORE any write. An invalid timestamp
	// must leave no Activity or Artifact behind.
	explicitAt, err := parseAt(*at)
	if err != nil {
		return err
	}
	// --path is a compatibility alias for --locator (the migration-007
	// rename); both spellings resolve to the same locator set.
	locatorCSV, err := resolveLocatorAlias(*artifactLocators, *artifactPathAlias)
	if err != nil {
		return err
	}
	// Normalize BEFORE the reconciled guards (the mcpLogTool rule): the raw
	// flag strings are not a valid proxy for "will write an artifact" when
	// entries may be blank — `--artifacts ' , '` would satisfy a raw-string
	// guard while the write loop below drops every entry, and
	// `--locator ' , '` would trip the commit-exclusivity guard despite
	// producing an empty locator list. Both guards and both write loops
	// consume these same normalized slices.
	artifactPaths := splitCSV(*artifacts)
	locatorValues := splitCSV(locatorCSV)
	// PINNED DECISION (Task 18e, RECONCILED in 18f/007): --repo requires
	// --artifacts, --locator or --commit — the repository edge attaches to
	// the entry's artifacts; with none there would be nothing to attach and
	// user intent would be dropped. Checked before any write so no partial
	// state is recorded.
	if *repo != "" && len(artifactPaths) == 0 && len(locatorValues) == 0 && *commit == "" {
		return errors.New("--repo requires --artifacts, --locator or --commit (the repository edge attaches to the entry's artifacts)")
	}
	// PINNED DECISION (Task 18f): --commit together with --artifacts or
	// --locator is a usage error — --commit pins exactly ONE commit
	// artifact; file paths/locators belong to --artifacts/--locator.
	// Checked before any write so no partial state is recorded.
	if *commit != "" && (len(artifactPaths) > 0 || len(locatorValues) > 0) {
		return errors.New("--commit cannot be combined with --artifacts/--locator (log file paths with --artifacts, a repo state with --commit)")
	}

	st, found, err := ReadState()
	if err != nil {
		return err
	}
	sid := *sessionID
	if sid == "" {
		if !found {
			return errors.New("no active session in this directory (aglog session start first)")
		}
		if st.Ended {
			return errEndedSession(st.SessionID)
		}
		sid = st.SessionID
	}
	actor := st.Actor
	if actor == "" {
		actor = "aglog"
	}
	// --actor specs (Task 18g): validate the name:type segments BEFORE any
	// write — an invalid actor_type is a usage error, not a DB error.
	for _, spec := range actorSpecs {
		if _, err := parseActorSpec(spec); err != nil {
			return err
		}
	}

	c := NewClient(LoadConfig())
	// --references (migration 007): the external-object artifacts this
	// activity is about. Validate existence (and Artifact type) BEFORE any
	// write — the Activity references edge must never point at a missing
	// document (a schema-valid insert would be the only other outcome).
	referenceIDs, err := validateArtifactReferences(c, splitCSV(*references))
	if err != nil {
		return err
	}
	// ONE commit per logical event (Task 18h): every document of this
	// entry — new actors, concepts, the repository, the artifacts (with
	// their commit pin / repository edge inline on creation), and the
	// Activity itself — collects into one write batch that flushes as a
	// single array POST with the logical message. The per-doc Ensure*
	// fan-out was 53% of the live DB's commit log (the disk-growth
	// multiplier); Ensure* remain for genuinely single-document paths.
	b := newWriteBatchAt(c, explicitAt)
	// Activity-level attribution (Task 18g): resolve the actors set BEFORE
	// any collect-write so a bad spec records nothing at all; a name:type
	// spec that creates an actor rides the same single commit.
	actorIDs, err := resolveActivityActors(c, actorSpecs, sid, b)
	if err != nil {
		return err
	}
	mentionIDs, err := b.addConcepts(splitCSV(*mentions))
	if err != nil {
		return err
	}
	// --repo (Task 18e): ensure the Repository node; remote/path are not
	// settable from `log` (empty args leave stored values alone).
	var repoID string
	if *repo != "" {
		if repoID, err = b.addRepository(*repo, "", ""); err != nil {
			return err
		}
	}
	var artifactIDs []string
	// --commit (Task 18f): pin the repo state as exactly ONE artifact
	// {locator: hash, commit: hash}, with the repository edge when --repo is
	// given. Mutually exclusive with --artifacts/--locator (checked above).
	// The pin and edge ride INLINE on a created artifact; a pre-existing
	// artifact keeps its stored document and the pins land as residual
	// Replaces.
	if *commit != "" {
		id, err := b.addArtifact(*commit, *artifactsKind, *commit, repoID, actor)
		if err != nil {
			return err
		}
		artifactIDs = append(artifactIDs, id)
	}
	for _, p := range artifactPaths {
		id, err := b.addArtifact(p, *artifactsKind, "", repoID, actor)
		if err != nil {
			return err
		}
		artifactIDs = append(artifactIDs, id)
	}
	// --locator/--path (migration 007): locators are the general identity
	// of the Artifact envelope (ARNs are stable ids), so log can mark an
	// external object as produced exactly like a file path.
	for _, locator := range locatorValues {
		id, err := b.addArtifact(locator, *artifactsKind, "", repoID, actor)
		if err != nil {
			return err
		}
		artifactIDs = append(artifactIDs, id)
	}
	// "produced" is emitted as [] (never null) even when --artifacts and
	// --commit are unset. rc3 settles Set properties as optional-on-insert —
	// an absent Set would be a legal insert — but the CLI always emits the
	// explicit empty array: explicit beats absent, so CLI writes and
	// hand-crafted writes agree on one document shape. mentions comes from
	// the batch's addConcepts, which (like EnsureConcepts) returns a
	// non-nil empty slice.
	if artifactIDs == nil {
		artifactIDs = []string{}
	}

	detailStr, err := readDetail(*detail)
	if err != nil {
		return err
	}

	doc := map[string]any{
		"@type":    "Activity",
		"kind":     *kind,
		"summary":  *summary,
		"at":       b.timestamp(),
		"session":  sid,
		"mentions": mentionIDs,  // Set: emitted explicitly (rc3: optional-on-insert; [] beats absent)
		"produced": artifactIDs, // Set: emitted explicitly (rc3: optional-on-insert; [] beats absent)
		"actors":   actorIDs,    // Set: written EXPLICITLY (never empty — default resolves [session.actor])
	}
	if detailStr != "" {
		doc["detail"] = detailStr
	}
	if *partOf != "" {
		doc["part_of"] = *partOf
	}
	if rel := splitCSV(*relatedTo); len(rel) > 0 {
		doc["related_to"] = rel
	}
	if len(referenceIDs) > 0 {
		// references (migration 007): the external-object artifacts this
		// activity is about. Explicit Set when non-empty; omitted when empty
		// (the Set is insert-optional and an empty reference set is noise).
		doc["references"] = referenceIDs
	}
	if *outcome != "" {
		doc["outcome"] = *outcome
	}
	// --seed: the identity-derived id (see the flag). Supplied BEFORE the
	// batch's other adds so the flush's primary carries it. The reference
	// set is part of the identity (migration 007): an activity about
	// instance A must not converge with one about instance B.
	if *seed {
		doc["@id"] = SeedActivityID(*kind, *summary, artifactIDs, mentionIDs, referenceIDs)
	}

	// ONE commit for the whole event: the batch's array POST carries the
	// Activity plus everything it references, with the logical message.
	id, err := b.flush(doc, actor, fmt.Sprintf("%s: %s", *kind, *summary))
	if err != nil {
		return err
	}
	if found {
		st.LastActivityID = id
		if err := WriteState(st); err != nil {
			return err
		}
	}
	fmt.Println(id)
	return nil
}

// attachArtifactCommit pins Artifact.commit on an existing artifact.
// Idempotent: an artifact already carrying the same commit is left
// untouched (no commit). Task 18f: --commit creates the artifact as
// {path: hash} and pins commit = hash in one logical step.
func attachArtifactCommit(c *Client, artifactID, commit, author string) (int, error) {
	doc, found, err := c.GetOne(artifactID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("artifact %s not found in db", artifactID)
	}
	return applyArtifactField(c, doc, artifactID, "commit", commit, false, author, "pin artifact commit "+commit)
}

// attachArtifactRepository sets Artifact.repository on an existing artifact.
// Idempotent: an artifact already pointing at repoID is left untouched (no
// commit). A differing existing repository is overwritten — the caller
// logging the artifact declares its repo, and the repository edge + hash-
// shaped path identify commits sufficiently (Task 18e).
func attachArtifactRepository(c *Client, artifactID, repoID, author string) (int, error) {
	doc, found, err := c.GetOne(artifactID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("artifact %s not found in db", artifactID)
	}
	return applyArtifactField(c, doc, artifactID, "repository", repoID, true, author, "attach artifact repository "+repoID)
}

// applyArtifactField sets one Artifact field (the commit pin or the
// repository edge) via a per-field conditional WOQL replace (plan Task
// 18j) — never a wholesale document PUT, so concurrent writers' OTHER
// fields always survive. doc is the caller's read: production passes the
// fresh GET, the interleave tests a deliberately stale one. Idempotent: a
// field already carrying value plans nothing and lands no commit at all.
// A differing stored value IS replaced (the caller logging the artifact
// declares its repo/pin — Tasks 18e/18f), but only through a transaction
// that first matches the value we read: a concurrent change surfaces as a
// conflict and the driver re-reads, re-plans and retries, bounded at
// maxConflictAttempts. Returns the conflicts observed.
func applyArtifactField(c *Client, doc map[string]any, artifactID, field, value string, node bool, author, message string) (int, error) {
	return applyConditional(c, artifactID, author, message, doc,
		fmt.Errorf("artifact %s not found in db", artifactID),
		func(d map[string]any) []fieldUpdate {
			if str(d, field) == value {
				return nil
			}
			return []fieldUpdate{{pred: field, old: str(d, field), new: value, node: node}}
		})
}
