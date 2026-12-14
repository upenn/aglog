package internal

import (
	"flag"
	"fmt"
)

// CmdInit creates the database (when missing) and applies the schema.
// Idempotent. Also seeds the registry's MigrationRecords — fresh databases
// carry no migration commits, so both paths to head (init, migrate-to-head)
// must write the same records (Task 18g convergence invariant).
func CmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	_ = fs.Parse(args)

	c := NewClient(LoadConfig())
	if !c.Ping() {
		return fmt.Errorf("TerminusDB not reachable at %s (docker compose up -d; env AGLOG_URL/AGLOG_KEY)", c.cfg.URL)
	}
	// Version-skew guard (Task 18g): a database whose schema still contains
	// the Agent class predates the actor model. PUTting the new-schema
	// classes onto unmigrated data would fail with raw engine errors (or,
	// worse, weaken) — refuse with intent instead. Only meaningful on an
	// existing database: a missing one is created below.
	if ok, err := c.DBExists(); err != nil {
		return err
	} else if ok {
		classes, err := c.schemaClassIDs()
		if err != nil {
			return err
		}
		if classes["Agent"] {
			return fmt.Errorf("database %s/%s still has the pre-actor schema (class Agent present) — run aglog migrate first (aglog migrate list)", c.cfg.Account, c.cfg.DB)
		}
		// Migration-007 gate: ApplySchema PUTs canonical head class docs and
		// SeedMigrationRecords writes MigrationRecord/007 unconditionally.
		// On an existing database that combination would bypass the
		// migration's honest-resume gate: a pre-007 schema would be
		// replaced instead of migrated, an already-007 schema with no
		// record would be rubber-stamped without the operator's
		// --accept-migrated-state acknowledgement, and an ambiguous or
		// wrong-shape schema could be overwritten. Classify the state
		// through the migration's own helpers and refuse anything that
		// is not either (a) a genuinely empty schema, or (b) canonical
		// 007 with its record already present.
		schema, err := c.ListSchema()
		if err != nil {
			return err
		}
		if err := checkExistingDB007Gate(c, schema); err != nil {
			return err
		}
		if err := checkExistingDB008Gate(c, schema); err != nil {
			return err
		}
		if err := checkExistingDB009Gate(c, schema); err != nil {
			return err
		}
	}
	if err := c.CreateDB("Agent Activity Graph", "Traceable, queryable log of agent work"); err != nil {
		return err
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		return err
	}
	if err := SeedMigrationRecords(c); err != nil {
		return err
	}
	// SchemaDocs also carries the @context document (vector-search config),
	// which is not a class — count real classes only.
	count := 0
	for _, d := range SchemaDocs() {
		if d["@type"] == "Class" {
			count++
		}
	}
	fmt.Printf("ok %s/%s (schema: %d classes)\n", c.cfg.Account, c.cfg.DB, count)
	return nil
}

// checkExistingDB007Gate is init's migration-007 honest-resume gate for an
// EXISTING database. It returns nil only when applying the canonical schema
// and seeding records is safe: the database schema is genuinely empty
// (a fresh/empty DB), or it is at canonical 007 with MigrationRecord/007
// already present. Every other state is refused BEFORE ApplySchema or
// SeedMigrationRecords, because that pair would replace class docs and
// write MigrationRecord/007 without the migration's verification.
//
// State classification is delegated to the migration's own helpers
// (schemaHas007, migration007OpsFor, verifyMigration007Applied) so init
// cannot drift from `aglog migrate 007`'s rules.
func checkExistingDB007Gate(c *Client, schema []map[string]any) error {
	artifact := schemaClass(schema, "Artifact")
	if artifact == nil {
		// No Artifact class: only a genuinely empty/fresh database may
		// take the ordinary CreateDB/ApplySchema/seed path. CreateDB mints
		// only the @context document, so any other schema document — a
		// Class, Enum, or other definition — proves this is an existing
		// non-empty schema. Applying the canonical docs and seeding records
		// would bypass the migration's gate too.
		for _, d := range schema {
			if typeOf(d) != "@context" {
				return fmt.Errorf("database %s/%s has an existing schema without the Artifact class — refusing to apply the canonical schema and seed migration records; run `aglog migrate 007` (or `aglog migrate list`) first", c.cfg.Account, c.cfg.DB)
			}
		}
		return nil
	}
	if schemaHas007(schema) {
		_, found, err := c.GetOne("MigrationRecord/007")
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		// Canonical 007 without its record is the crash-resume state.
		// Applying the canonical docs and seeding records would
		// rubber-stamp locator preservation without the operator's
		// explicit acknowledgement — the exact hole migration 007's
		// honest-resume gate closes. Run the same verification
		// --accept-migrated-state runs so the refusal is informed, but
		// never write the record from init.
		if err := verifyMigration007Applied(c, nil); err != nil {
			return fmt.Errorf("database %s/%s has the canonical 007 schema but no MigrationRecord/007, and the already-migrated state does not verify: %v — refusing to record; inspect the Artifacts, then run `aglog migrate 007 --accept-migrated-state`", c.cfg.Account, c.cfg.DB, err)
		}
		return fmt.Errorf("database %s/%s has the canonical 007 schema but no MigrationRecord/007: %w", c.cfg.Account, c.cfg.DB, errMigration007StateUnproven)
	}
	// Not canonical: let the migration's planner classify it. Its errors
	// cover both path+locator, neither, and wrong type/cardinality; a
	// successful plan means the state is repairable by the migration
	// itself (pre-007, or a partially-applied 007) — either way init must
	// not apply the canonical docs and seed the record.
	ops, err := migration007OpsFor(schema)
	if err != nil {
		return fmt.Errorf("database %s/%s has an unexpected Artifact schema state — refusing to apply the canonical schema: %w", c.cfg.Account, c.cfg.DB, err)
	}
	if len(ops) > 0 {
		if _, hasPath := artifact["path"]; hasPath {
			return fmt.Errorf("database %s/%s has the pre-007 Artifact schema (path, no locator) — run `aglog migrate 007` first", c.cfg.Account, c.cfg.DB)
		}
		return fmt.Errorf("database %s/%s has an incomplete migration-007 Artifact schema — run `aglog migrate 007` first", c.cfg.Account, c.cfg.DB)
	}
	// Defensive: migration007OpsFor returning an empty plan while
	// schemaHas007 is false should be unreachable, but never let it
	// fall through to the canonical PUT + seed.
	return fmt.Errorf("database %s/%s is not at the canonical 007 schema — run `aglog migrate 007` first", c.cfg.Account, c.cfg.DB)
}

// checkExistingDB008Gate is init's migration-008 honest-resume gate for an
// EXISTING database. It runs AFTER the 007 gate (which preserves every
// pre-007/wrong-shape refusal) and returns nil only when applying the
// canonical head schema and seeding records is safe:
//
//   - genuinely empty schema (fresh/empty DB): init may create 008 and seed
//     the registry, because there is no data to backfill;
//   - canonical 008 with MigrationRecord/008: ordinary idempotent no-op;
//   - canonical 007 with its record: REFUSE the init-time upgrade and direct
//     the operator to `aglog migrate 008` (init must not backfill or seed
//     008 for work it did not do);
//   - canonical 008 without its record: REFUSE and direct the operator to
//     `aglog migrate 008 --accept-migrated-state`; never seed the record.
//
// Everything else is refused before ApplySchema/SeedMigrationRecords, so a
// populated or ambiguous database can never be rubber-stamped.
func checkExistingDB008Gate(c *Client, schema []map[string]any) error {
	nonContext := 0
	for _, d := range schema {
		if typeOf(d) != "@context" {
			nonContext++
		}
	}
	if nonContext == 0 {
		return nil // genuinely fresh/empty: the ordinary create/seed path
	}
	if schemaHas008(schema) {
		_, found, err := c.GetOne("MigrationRecord/008")
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		return fmt.Errorf("database %s/%s has the canonical 008 schema but no MigrationRecord/008: %w",
			c.cfg.Account, c.cfg.DB, errMigration008StateUnproven)
	}
	// Not canonical 008. The 007 gate has already refused pre-007 and
	// canonical-007-without-record states, so reaching here with no 007
	// record is defensive; the normal path is a populated, recorded 007
	// database that needs the explicit migration.
	if _, found, err := c.GetOne("MigrationRecord/007"); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("database %s/%s is not at the canonical 007 schema — run `aglog migrate 007` first", c.cfg.Account, c.cfg.DB)
	}
	ops, err := migration008OpsFor(schema)
	if err != nil {
		return fmt.Errorf("database %s/%s has an unexpected migration-008 schema state — refusing to apply the canonical schema: %w (inspect it, then run `aglog migrate 008`)", c.cfg.Account, c.cfg.DB, err)
	}
	if len(ops) > 0 {
		return fmt.Errorf("database %s/%s is at migration 007; run `aglog migrate 008` first (init must not upgrade a populated database or seed MigrationRecord/008)", c.cfg.Account, c.cfg.DB)
	}
	return fmt.Errorf("database %s/%s is not at the canonical 008 schema — run `aglog migrate 008` first", c.cfg.Account, c.cfg.DB)
}

// checkExistingDB009Gate is init's migration-009 honest-resume gate for an
// EXISTING database — the head-aware successor to the 008 gate. It runs
// AFTER the 007/008 gates (which preserve every pre-007/008 refusal) and
// returns nil only when applying the canonical schema and seeding records
// is safe:
//
//   - genuinely empty schema (fresh/empty DB): init creates canonical head
//     (009) directly and seeds the registry — there is no data to backfill;
//   - canonical 009 with MigrationRecord/009: ordinary idempotent no-op;
//   - canonical 008 with its record: REFUSE the init-time upgrade and direct
//     the operator to `aglog migrate 009` (init must not add the 009 schema
//     to a populated 008 database, nor seed a record for work it did not do);
//   - canonical 009 without its record: REFUSE and direct the operator to
//     `aglog migrate 009` (the migration resumes the unrecorded state: its
//     state-check passes, the read-back gate re-verifies, the record lands —
//     never seed it here);
//   - anything else: refuse (run `aglog migrate 009` first).
//
// Without this gate a normal populated 008 database took the ordinary path:
// ApplySchema(SchemaDocs()) added Concept.parent, then
// SeedMigrationRecords certified 009 for a migration that never ran, and
// `aglog migrate 009` then reported "already applied" (the 009 review's
// blocker reproduction).
func checkExistingDB009Gate(c *Client, schema []map[string]any) error {
	nonContext := 0
	for _, d := range schema {
		if typeOf(d) != "@context" {
			nonContext++
		}
	}
	if nonContext == 0 {
		return nil // genuinely fresh/empty: the ordinary create/seed path
	}
	if schemaHas009(schema) {
		_, found, err := c.GetOne("MigrationRecord/009")
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		return fmt.Errorf("database %s/%s has the canonical 009 schema but no MigrationRecord/009 — run `aglog migrate 009` to record it (init must not seed MigrationRecord/009)", c.cfg.Account, c.cfg.DB)
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil {
		return err
	} else if found {
		return fmt.Errorf("database %s/%s is at migration 008; run `aglog migrate 009` first (init must not upgrade a populated database or seed MigrationRecord/009)", c.cfg.Account, c.cfg.DB)
	}
	return fmt.Errorf("database %s/%s is not at the canonical 009 schema — run `aglog migrate 009` first", c.cfg.Account, c.cfg.DB)
}
