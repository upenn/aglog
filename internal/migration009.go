package internal

// Migration 009 — Concept.parent (the concept hierarchy; concept-curation
// proposal Phase A, 2026-12-10). One additive optional class property, so
// the change is a class-doc PUT on the migration-003 precedent (there is
// no native /api/migration op for adding an optional class property):
//
//   - the schema step is state-checked — a database already at head lands
//     no commit at all (the applyEmbeddingTemplates resume rule);
//   - the PUT carries the Concept doc AS OF 009 (label, description,
//     parent, @metadata) — explicit keys, never SchemaDocs() wholesale,
//     so a later migration's Concept property cannot leak into a
//     pre-009 database through 009's PUT (the classDocAgainst pruning
//     rule handles class-typed properties only);
//   - no instance backfill: existing concepts are top-level by
//     definition until curated (`aglog link parent`).
//
// Riding the same landing (one reviewable arc, spec §4 M009-AC): the
// read-side projection (parseConcept.parent, BuildGraph's parent link),
// the project-scope ancestor closure, and the review orphan rule v3 — a
// concept with children is curated structure, not an orphan. The pinned
// review-findings AglogQuery self-heals to v3 on the next head /review
// (EnsureAglogQuery replaces on version or AST drift), so 009 needs no
// review-query data migration.

import "fmt"

const migration009Description = "concept-hierarchy: Concept.parent opt(Concept) — the single-valued parent edge, curated via `aglog link parent` (replace semantics; the predicate shared with Session→Session delegation); the class-doc PUT preserves the migration-003 @metadata.embedding block; the review orphan rule v3 (a concept with children is not an orphan) rides the same landing — the pinned review-findings AglogQuery self-heals on the next head /review."

// migration009ConceptClass renders the Concept class doc AS OF 009: the
// canonical doc carrying exactly the 009 property set (label,
// description, parent) plus the @metadata block. Explicit keys — not
// SchemaDocs() wholesale — so a LATER migration's Concept property never
// leaks into a pre-009 database through 009's PUT.
func migration009ConceptClass() map[string]any {
	for _, d := range SchemaDocs() {
		if idOf(d) != "Concept" {
			continue
		}
		out := map[string]any{"@type": "Class", "@id": "Concept"}
		for _, k := range []string{"@key", "label", "description", "parent", "@metadata"} {
			if v, ok := d[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	panic("SchemaDocs: Concept class missing") // canonical schema invariant
}

// migration009DryRun simulates the class-doc PUT client-side (the engine
// cannot: a class-doc PUT is not a native migration op) — the
// migration-003 dry-run shape. The post-migration schema is the current
// listing with the Concept doc replaced by its canonical (as-of-009)
// version; the operation count is 1 when it differs, 0 on a database
// already at head. A pure simulation — writes nothing.
func migration009DryRun(c *Client) (MigrationDryRun, error) {
	schema, err := c.ListSchema()
	if err != nil {
		return MigrationDryRun{}, err
	}
	want := migration009ConceptClass()
	post := append([]map[string]any(nil), schema...)
	changed := 0
	for i, d := range post {
		if idOf(d) == "Concept" {
			if canonicalDoc(d) != canonicalDoc(want) {
				changed++
			}
			post[i] = want
		}
	}
	return MigrationDryRun{InstanceOperations: 0, SchemaOperations: changed, PostSchema: post}, nil
}

// applyMigration009 lands 009 state-checked: the Concept class-doc PUT
// (with parent, preserving @metadata), then the record — each step checks
// current state first, so a partial failure re-applies as a no-op on the
// completed step (the multi-commit resume rule).
func applyMigration009(c *Client) error {
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	want := migration009ConceptClass()
	found := false
	stale := []map[string]any{}
	for _, d := range schema {
		if idOf(d) == "Concept" {
			found = true
			if canonicalDoc(d) != canonicalDoc(want) {
				stale = append(stale, want)
			}
		}
	}
	if !found {
		return fmt.Errorf("migration 009: Concept class not found in the schema")
	}
	if len(stale) > 0 {
		if err := c.putSchemaClassDocs(stale, "migration 009 concept-hierarchy (schema: Concept.parent)"); err != nil {
			return err
		}
		// Honest-record gate (review MINOR, applied pre-commit): the
		// record waits for a stored-state read-back, not for the PUT
		// call returning — a 2xx-but-not-landed PUT must not leave a
		// permanently lying record (migrateApply refuses re-runs once
		// a record exists). The 003/007 precedent.
		after, err := c.ListSchema()
		if err != nil {
			return err
		}
		landed := false
		for _, d := range after {
			if idOf(d) == "Concept" && canonicalDoc(d) == canonicalDoc(want) {
				landed = true
			}
		}
		if !landed {
			return fmt.Errorf("migration 009: Concept.parent not present after the schema PUT — record not written; re-run aglog migrate 009 to resume")
		}
	}
	return writeMigrationRecord(c, "009", migration009Description)
}

var migration009 = Migration{
	ID:          "009",
	Description: migration009Description,
	DryRun:      migration009DryRun,
	Apply:       applyMigration009,
}
