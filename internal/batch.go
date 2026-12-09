package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// writeBatch collects the documents of ONE logical event and flushes them
// as ONE TerminusDB commit (plan Task 18h). The Ensure* helpers each do
// GET-then-own-POST — one commit per document — which made 53% of the
// live DB's commit log ensure-family noise; every commit mints an
// immutable delta layer plus rollup layers, so commit-per-doc was the
// disk-growth multiplier. The batch keeps the SAME GET pre-flight and the
// SAME document shapes (the wire contract is unchanged — only the commit
// cadence collapses) and collects the missing documents for one array
// POST: the document API resolves referential integrity in array order
// within a single commit.
//
// Ordering rule: referenced documents are added BEFORE the documents that
// reference them (repository before artifacts, concepts/actors before the
// activity, actor/project/repository before the session). The primary
// document — the event's own document, which references the rest — is
// appended last by flush.
//
// Residual commits (documented, rare paths): an update cannot ride the
// single insert commit, so the add methods queue them (repository drift
// merges, commit/repository pins on PRE-EXISTING artifacts) and the flush
// issues them AFTER the event's commit, each its own commit — conditional
// per-field WOQL transactions (plan Task 18j), never wholesale document
// PUTs. The common forward path queues nothing.
type writeBatch struct {
	c       *Client
	docs    []map[string]any
	pending []func() error // residual conditional applies, run after the event's commit
	// at is the event's explicit timestamp (normalized RFC3339), when the
	// caller supplied one. Empty keeps the pre-explicit-at behavior: each
	// document stamps nowUTC() independently. A non-empty at is shared by every
	// document created by this logical event (Activity + its artifacts),
	// so backfill/import writes are temporally coherent.
	at string
	// coProjects are the EXISTING projects this event's mention set
	// references (the co-mention derivation input, resolved once in
	// addConcepts; nil when the event mentions no project).
	coProjects []Project
	// upsert selects full-document upsert flush semantics for the
	// migration-008 runtime write surfaces (session start, usage add):
	// existing Provider/Model/Harness/Actor/Repository documents are sent
	// as merged full documents in the SAME array request as the new
	// Session/ModelUsage documents. Log/know batches leave this false and
	// keep the insert-only POST path (and its duplicate-race recovery).
	upsert bool
}

func newWriteBatch(c *Client) *writeBatch { return &writeBatch{c: c} }

// newUpsertBatch builds a batch whose flush is one full-document upsert
// request. See putUpsert for why this is a PUT with create=true rather
// than POST with overwrite=true.
func newUpsertBatch(c *Client) *writeBatch { return &writeBatch{c: c, upsert: true} }

// newWriteBatchAt builds the batch for an event with an explicit timestamp.
// The caller must pass a parseAt-normalized value; empty is equivalent to
// newWriteBatch (per-document nowUTC()).
func newWriteBatchAt(c *Client, at string) *writeBatch { return &writeBatch{c: c, at: at} }

// timestamp returns the event's explicit timestamp, or nowUTC() when the
// caller did not supply one. All documents of one event use the same value
// when at is set.
func (b *writeBatch) timestamp() string {
	if b.at != "" {
		return b.at
	}
	return nowUTC()
}

// add appends doc to the batch, deduplicating by @id (first add wins).
// Callers must add referenced documents first (see the ordering rule).
func (b *writeBatch) add(doc map[string]any) {
	if id := str(doc, "@id"); id != "" {
		for _, d := range b.docs {
			if str(d, "@id") == id {
				return
			}
		}
	}
	b.docs = append(b.docs, doc)
}

// addConcept ensures a Concept in the batch — EnsureConcept's semantics
// (the Slugify'd label is the @id, the ORIGINAL text is the stored label;
// empty labels are skipped silently) minus its own commit.
func (b *writeBatch) addConcept(label string) (string, error) {
	slug := Slugify(label)
	if slug == "" {
		return "", nil
	}
	id := "Concept/" + slug
	if _, found, err := b.c.GetOne(id); err != nil {
		return "", err
	} else if !found {
		b.add(map[string]any{"@type": "Concept", "@id": id, "label": label})
	}
	return id, nil
}

// addConcepts ensures a list of Concepts and returns their ids
// (EnsureConcepts' semantics). It is also the mention fan-out, so it is
// where the co-mention derivation input is resolved: mention ids whose
// slug matches an EXISTING project reference that project, and the flush
// derives the pairwise Project↔Project edges for the event (comention.go).
// The project resolution is ONE Projects() list call per event that
// mentions anything — zero calls for mention-less writes.
func (b *writeBatch) addConcepts(labels []string) ([]string, error) {
	ids := make([]string, 0, len(labels))
	for _, l := range labels {
		id, err := b.addConcept(l)
		if err != nil {
			return nil, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		projects, err := b.c.Projects()
		if err != nil {
			return nil, err
		}
		b.coProjects = projectsForConceptIDs(projects, ids)
	}
	return ids, nil
}

// addActor ensures an Actor in the batch — EnsureActor's semantics (an
// EXPLICIT actor_type on create; an existing actor is returned as-is),
// extended by migration 006: ANY known identity handle resolves to the
// existing node, and a qualified owner/agent declaration mints the
// owner-qualified id (Actor/<owner-slug>/<agent-slug>) with operated_by →
// the human owner (actor.go ensureActor).
func (b *writeBatch) addActor(name, actorType string) (string, error) {
	return ensureActor(b.c, b, name, actorType)
}

// batchedDoc returns the document already collected in this batch, if any.
// It lets session-start resolve the actor type of a NEW actor (which is
// still only in the batch) without a read that would not see it.
func (b *writeBatch) batchedDoc(id string) (map[string]any, bool) {
	for _, d := range b.docs {
		if str(d, "@id") == id {
			return d, true
		}
	}
	return nil, false
}

// actorDoc resolves an actor for session-start harness decisions: the
// batched document for a newly minted actor, else the stored document.
func (b *writeBatch) actorDoc(id string) (map[string]any, bool, error) {
	if d, ok := b.batchedDoc(id); ok {
		return d, true, nil
	}
	return b.c.GetOne(id)
}

// setActorInstanceOf sets instance_of on an actor. A newly minted actor is
// already in the batch, so its document is mutated in place (first-add-wins
// dedupe must not drop the update); an existing actor is read, merged and
// added as a full document so the upsert flush replaces it atomically with
// the rest of the event.
func (b *writeBatch) setActorInstanceOf(actorID, harnessID string) error {
	if d, ok := b.batchedDoc(actorID); ok {
		d["instance_of"] = harnessID
		return nil
	}
	doc, found, err := b.c.GetOne(actorID)
	if err != nil {
		return err
	}
	if !found || typeOf(doc) != "Actor" {
		return fmt.Errorf("actor %s not found while setting instance_of", actorID)
	}
	doc["instance_of"] = harnessID
	b.add(doc)
	return nil
}

// addProject ensures a Project in the batch (EnsureProject's semantics:
// desc only used at creation).
func (b *writeBatch) addProject(name, desc string) (string, error) {
	// Identity resolution (migration 005): slug id, then current name,
	// then names-history aliases — the writeBatch path shares
	// EnsureProject's never-mint-twice rule, so a session declaring a
	// renamed or merged-away name attaches to the surviving node.
	id, err := findProject(b.c, name)
	if err != nil {
		return "", err
	}
	if id == "" {
		if id, err = ProjectID(name); err != nil {
			return "", err
		}
		doc := map[string]any{"@type": "Project", "@id": id, "name": name, "started_at": nowUTC()}
		if desc != "" {
			doc["description"] = desc
		}
		b.add(doc)
	}
	return id, nil
}

// addRepository ensures a Repository in the batch. Creation is the common
// forward path (the document rides the event's commit). The RARE drift
// path — the repository exists and a non-empty remote/path argument
// differs from the stored value (EnsureRepository's Replace-on-drift
// semantics) — queues the conditional drift apply as a residual commit the
// flush issues after the event's commit; empty arguments leave stored
// values alone, so `log --repo` never queues anything.
func (b *writeBatch) addRepository(name, remote, path string) (string, error) {
	slug := Slugify(name)
	if slug == "" {
		return "", errors.New("ensure repository: name is empty")
	}
	id := "Repository/" + slug
	doc, found, err := b.c.GetOne(id)
	if err != nil {
		return "", err
	}
	if !found {
		b.add(repositoryBody(id, slug, remote, path))
		return id, nil
	}
	if len(repositoryDriftPlan(doc, remote, path)) > 0 {
		if b.upsert {
			// Migration-008 upsert batches carry the merged full
			// Repository document in the SAME request as the rest of
			// the event, so the one-transaction contract has no
			// residual commit. Non-empty arguments overwrite; empty
			// ones preserve the stored values.
			merged := cloneDocShallow(doc)
			if remote != "" {
				merged["remote"] = remote
			}
			if path != "" {
				merged["path"] = path
			}
			b.add(merged)
		} else {
			b.pending = append(b.pending, func() error {
				_, err := applyRepositoryDrift(b.c, doc, id, slug, remote, path)
				return err
			})
		}
	}
	return id, nil
}

// addArtifact ensures an Artifact in the batch, keyed by locator. The
// optional commit pin
// and repository edge are written INLINE on a newly created artifact —
// the common forward path lands the complete document (identical shape to
// ensure-then-pin-then-attach) in the event's one commit, no residual
// commits. A PRE-EXISTING artifact keeps its stored document and the pins
// are queued as conditional applies after the flush (Task 18h's documented
// rare path: pin/attach on pre-existing artifacts stay separate commits).
// Pins that already match the stored values are no-ops
// (attachArtifact* semantics).
func (b *writeBatch) addArtifact(locator, kind, commit, repoID, author string) (string, error) {
	id := ArtifactID(locator)
	if _, found, err := b.c.GetOne(id); err != nil {
		return "", err
	} else if !found {
		doc := map[string]any{"@type": "Artifact", "@id": id, "locator": locator, "at": b.timestamp()}
		if kind != "" {
			doc["kind"] = kind
		}
		if commit != "" {
			doc["commit"] = commit
		}
		if repoID != "" {
			doc["repository"] = repoID
		}
		b.add(doc)
		return id, nil
	}
	if commit != "" {
		b.pending = append(b.pending, func() error {
			_, err := attachArtifactCommit(b.c, id, commit, author)
			return err
		})
	}
	if repoID != "" {
		b.pending = append(b.pending, func() error {
			_, err := attachArtifactRepository(b.c, id, repoID, author)
			return err
		})
	}
	return id, nil
}

// putUpsert performs the migration-008 runtime upsert transaction: one
// PUT of the complete document array with create=true, which replaces
// existing ids and creates missing ones (server-minting UuidV7 ids for
// documents without @id). The whole array is one atomic commit.
func (c *Client) putUpsert(docs []map[string]any, author, message string) ([]string, error) {
	params := url.Values{
		"author":  {author},
		"message": {message},
		"create":  {"true"},
	}
	data, status, err := c.do("PUT", c.docPath(), params, docs)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("upsert documents", status, data)
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, fmt.Errorf("decode upsert ids: %w; body: %s", err, truncate(string(data), 300))
	}
	for i, id := range ids {
		ids[i] = trimBase(id)
	}
	return ids, nil
}

// flush appends primary — the event's own document, referencing the
// collected ones — and lands the whole batch as ONE commit: a single
// array POST with the LOGICAL event message (author and message land on
// the one commit; the per-doc "ensure concept X" noise is gone). The
// co-mention derivation follows as its own single WOQL commit (an array
// POST cannot mutate documents that already exist, so the Project↔Project
// edges cannot ride the event's commit — they land in the SAME command,
// immediately after, one AddTriple transaction for all of the event's
// pairs; a crash between the two commits is repaired by re-running
// `aglog backfill-comentions`). Queued residual conditional applies
// (rare drift/pin paths) run afterwards, each its own commit. Returns the
// primary document's id.
func (b *writeBatch) flush(primary map[string]any, author, message string) (string, error) {
	if primary != nil {
		b.add(primary)
	}
	// primaryID: the caller-supplied primary id (the --seed path) — the
	// flush's identity answer when the primary already exists.
	primaryID := ""
	if primary != nil {
		primaryID = str(primary, "@id")
	}
	docs := b.docs
	if b.upsert {
		// Migration-008 runtime surfaces: merged FULL documents for
		// existing nodes plus the new session/usage docs in one
		// request. TerminusDB's POST overwrite=true does NOT replace a
		// stored document on the :6364 engine — it merges properties,
		// so a changed name becomes a two-valued property (probed on
		// v12.1.0-rc5). The document API's true full-document upsert
		// is PUT with create=true: it replaces the ids that exist,
		// creates the ids that do not (including server-minted UuidV7
		// ids for documents without @id), and commits the whole array
		// atomically. That is the equivalent single transaction the
		// runtime contract requires.
		ids, err := b.c.putUpsert(docs, author, message)
		if err != nil {
			return "", err
		}
		if len(ids) == 0 {
			return "", errors.New("write batch: server returned no document ids")
		}
		return b.landed(ids, primaryID, author, message)
	}
	for {
		ids, err := b.c.Post(docs, author, message, false)
		if err == nil {
			if len(ids) == 0 {
				return "", errors.New("write batch: server returned no document ids")
			}
			return b.landed(ids, primaryID, author, message)
		}
		if !errors.Is(err, ErrDuplicateDocument) {
			return "", err
		}
		// Batch-aware race recovery (createRaceDoc generalized to the
		// array case): the POST is all-or-nothing, so a concurrent creator
		// of ANY batched id fails the whole flush. Re-read ALL batch ids —
		// an id that now exists is the RACE WINNER's document (idempotent
		// ensure semantics: the winner IS the correct document), so accept
		// it and retry with only the missing ones. Primary documents carry
		// server-minted ids and never collide. Each iteration either drops
		// a document or surfaces the original error, so the loop
		// terminates.
		missing := make([]map[string]any, 0, len(docs))
		for _, d := range docs {
			id := str(d, "@id")
			if id == "" {
				missing = append(missing, d) // server-minted primary
				continue
			}
			if _, found, gerr := b.c.GetOne(id); gerr != nil || !found {
				missing = append(missing, d)
			}
		}
		if len(missing) == len(docs) {
			// No batched id is visible yet — not a race the re-read can
			// resolve; surface the original duplicate error.
			return "", err
		}
		if len(missing) == 0 && primaryID != "" {
			// Every batched id already exists and the primary carries a
			// caller id: the idempotent SEED rediscovery — the same seed
			// event re-played against the same database. The winner IS
			// the caller's own prior write; treat the batch as landed
			// (every closure below is an upsert or a no-op). --at is a
			// creation-time assertion here: replay NEVER rewrites the
			// stored timestamp, even when this invocation supplied a
			// different one.
			return b.landed([]string{primaryID}, primaryID, author, message)
		}
		docs = missing
	}
}

// landed is the flush's success tail: the co-mention derivation, the
// pending residual closures, and the flush's identity answer — the
// caller-supplied primary id when there is one (the seed path; a seeded
// primary that already exists is never re-POSTed, so no server echo can
// carry it), else the last POSTed id (the primary is the array's last
// document, so its id is the last one).
func (b *writeBatch) landed(ids []string, primaryID, author, message string) (string, error) {
	// Co-mention derivation (comention.go): the event's mention set
	// referenced 2+ existing projects → the canonical pair edges, minus
	// what already exists, in one commit. Nothing to derive → no commit
	// at all (the commit-cadence rule).
	if len(b.coProjects) >= 2 {
		edges := missingCoMentionEdges(b.coProjects,
			coMentionEdgesFor(projectIDsOf(b.coProjects)))
		if len(edges) > 0 {
			msgs := make([]string, 0, len(edges))
			for _, e := range edges {
				msgs = append(msgs, coMentionEdgeString(e))
			}
			if err := applyCoMentionEdges(b.c, edges, author,
				"derive co_mention: "+strings.Join(msgs, ", ")); err != nil {
				return "", err
			}
		}
	}
	for _, f := range b.pending {
		if err := f(); err != nil {
			return "", err
		}
	}
	if primaryID != "" {
		return primaryID, nil
	}
	// Ordering assumption: putUpsert returns the engine's ids in request
	// order, and flush() appends the primary document last, so the final
	// id is the primary's.
	return ids[len(ids)-1], nil
}
