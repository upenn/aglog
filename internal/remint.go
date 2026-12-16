package internal

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// Actor re-mint (migration 008) is the explicit operator move from a
// legacy unqualified Actor/<slug> to an owner-qualified
// Actor/<owner-slug>/<agent-slug>. It is never automatic: the source id
// is identity, and only this command may move it. The graph rewrite is
// one atomic WOQL transaction; the working-directory state file is
// repaired afterwards with the existing atomic temp-file rename.

// RemintInput is the transport-neutral re-mint request shared by the CLI
// and the MCP tool.
type RemintInput struct {
	From   string `json:"from"`
	To     string `json:"to"`
	DryRun bool   `json:"dry_run"`
}

// RemintResult reports the resolved endpoints and the number of records
// whose references were rewritten. Actors counts child actors re-homed
// from the legacy source to the human owner; source deletion and target
// creation are implicit in From/To. StateFile reports whether
// .aglog-session.json was (or, for a dry run, would be) changed.
type RemintResult struct {
	From            string `json:"from"`
	To              string `json:"to"`
	Sessions        int    `json:"sessions"`
	Activities      int    `json:"activities"`
	Actors          int    `json:"actors"`
	IdentityEntries int    `json:"identity_entries"`
	StateFile       bool   `json:"state_file"`
	DryRun          bool   `json:"dry_run"`
	// Repair reports the rebirth repair mode (both ids exist and the
	// target is the owner-qualified same-slug agent): re-point + delete
	// instead of a collision refusal.
	Repair bool `json:"repair"`
}

type remintIDPlan struct {
	from       string
	to         string
	ownerID    string
	sourceSlug string
}

// parseRemintIDs enforces the operator-facing id shapes before any read or
// write: source is exactly Actor/<slug>, target is exactly
// Actor/<owner-slug>/<agent-slug>, and the agent slug is unchanged.
func parseRemintIDs(from, to string) (remintIDPlan, error) {
	var p remintIDPlan
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" {
		return p, errors.New("actor remint requires --from Actor/<slug> and --to Actor/<owner-slug>/<agent-slug>")
	}
	fp := strings.Split(from, "/")
	if len(fp) != 2 || fp[0] != "Actor" || fp[1] == "" || strings.TrimSpace(fp[1]) != fp[1] {
		return p, fmt.Errorf("re-mint source %q must be a legacy unqualified Actor/<slug> id", from)
	}
	tp := strings.Split(to, "/")
	if len(tp) != 3 || tp[0] != "Actor" || tp[1] == "" || tp[2] == "" ||
		strings.TrimSpace(tp[1]) != tp[1] || strings.TrimSpace(tp[2]) != tp[2] {
		return p, fmt.Errorf("re-mint target %q must be owner-qualified Actor/<owner-slug>/<agent-slug>", to)
	}
	if tp[2] != fp[1] {
		return p, fmt.Errorf("re-mint target agent slug %q must equal source slug %q", tp[2], fp[1])
	}
	return remintIDPlan{
		from:       from,
		to:         to,
		ownerID:    "Actor/" + tp[1],
		sourceSlug: fp[1],
	}, nil
}

// RemintActor performs the explicit legacy-actor re-mint. Validation and
// all reads complete before any write; the graph mutation is one atomic
// WOQL transaction. A dry run performs the same reads/validation and
// reports what would change without touching graph or state.
func RemintActor(c *Client, in RemintInput) (RemintResult, error) {
	var res RemintResult
	plan, err := parseRemintIDs(in.From, in.To)
	if err != nil {
		return res, err
	}
	res = RemintResult{From: plan.from, To: plan.to, DryRun: in.DryRun}

	sourceDoc, sourceFound, err := c.GetOne(plan.from)
	if err != nil {
		return res, err
	}
	if sourceFound && typeOf(sourceDoc) != "Actor" {
		return res, fmt.Errorf("re-mint source %s exists but is %s, not Actor", plan.from, typeOf(sourceDoc))
	}
	targetDoc, targetFound, err := c.GetOne(plan.to)
	if err != nil {
		return res, err
	}
	if targetFound && typeOf(targetDoc) != "Actor" {
		return res, fmt.Errorf("re-mint target %s exists but is %s, not Actor", plan.to, typeOf(targetDoc))
	}

	source := parseActor(sourceDoc)
	if sourceFound {
		if source.ActorType() == "human" {
			return res, fmt.Errorf("re-mint source %s is human; only a non-human legacy actor can be re-minted", plan.from)
		}
		if source.OperatedBy() != "" && source.OperatedBy() != plan.ownerID {
			return res, fmt.Errorf(
				"re-mint source %s has operated_by %s, which does not match target owner %s",
				plan.from, source.OperatedBy(), plan.ownerID)
		}
	}
	// Repair mode (the 2026-12-10 rebirth incident class): both ids
	// exist. parseRemintIDs has already guaranteed the target is the
	// owner-qualified same-slug form, and the checks above confirmed a
	// non-human source with compatible tenancy. The repair opens ONLY
	// when the existing target is the same actor type under the owner
	// implied by --to (an empty operated_by is filled); any other
	// both-exist shape is a genuine identity collision and still refuses.
	repair := false
	if sourceFound && targetFound {
		target := parseActor(targetDoc)
		switch {
		case target.ActorType() != source.ActorType():
			return res, fmt.Errorf(
				"re-mint target collision: %s exists as actor_type %s while source %s is %s (refusing to merge or overwrite)",
				plan.to, target.ActorType(), plan.from, source.ActorType())
		case target.OperatedBy() == "" || target.OperatedBy() == plan.ownerID:
			repair = true
		default:
			return res, fmt.Errorf(
				"re-mint target collision: %s is operated by %s, not the owner %s implied by --to (refusing to merge or overwrite)",
				plan.to, target.OperatedBy(), plan.ownerID)
		}
	}
	res.Repair = repair
	if !sourceFound && !targetFound {
		return res, sentinelErrorf(ErrNotFound,
			"re-mint source %s and target %s are both absent", plan.from, plan.to)
	}

	// The target owner must already exist as a human: tenancy never
	// implicitly mints a human, and operated_by must never point at the
	// non-human target. Existence/collision outcomes are decided first so
	// "both absent" is always the documented not-found result.
	ownerDoc, ownerFound, err := c.GetOne(plan.ownerID)
	if err != nil {
		return res, err
	}
	if !ownerFound || typeOf(ownerDoc) != "Actor" {
		return res, fmt.Errorf("re-mint owner %s not found (the owner must exist as an actor_type=human before re-mint)", plan.ownerID)
	}
	if str(ownerDoc, "actor_type") != "human" {
		return res, fmt.Errorf("re-mint owner %s is actor_type %q, not human", plan.ownerID, str(ownerDoc, "actor_type"))
	}

	// The idempotent source-absent path may repair a missing
	// operated_by, preserve an existing human one, and must refuse a
	// non-human one. The source-present target-create path is validated
	// above (source operated_by is empty or the owner).
	targetNeedsOwner := false
	if targetFound {
		target := parseActor(targetDoc)
		switch ob := target.OperatedBy(); ob {
		case "":
			targetNeedsOwner = true
		default:
			obDoc, found, err := c.GetOne(ob)
			if err != nil {
				return res, err
			}
			if !found || typeOf(obDoc) != "Actor" || str(obDoc, "actor_type") != "human" {
				return res, fmt.Errorf(
					"re-mint target %s has non-human operated_by %s; it must resolve to a human actor",
					plan.to, ob)
			}
		}
	}

	// Snapshot every reference class before planning the transaction.
	// Counts are reported from this pre-remint graph, including on a
	// dry run.
	actors, err := c.Actors()
	if err != nil {
		return res, err
	}
	sessions, err := c.Sessions()
	if err != nil {
		return res, err
	}
	activities, err := c.Activities()
	if err != nil {
		return res, err
	}
	for _, s := range sessions {
		if s.ActorID() == plan.from {
			res.Sessions++
		}
	}
	for _, a := range activities {
		for _, id := range a.Actors() {
			if id == plan.from {
				res.Activities++
				break
			}
		}
	}
	for _, a := range actors {
		if a.ID() != plan.from && a.OperatedBy() == plan.from {
			res.Actors++
		}
	}

	var sourceEntries []IdentityEntry
	otherEntryRefs := make(map[string][]string)
	if sourceFound {
		entries, err := c.IdentityEntries()
		if err != nil {
			return res, err
		}
		sourceEntries, err = remintSourceEntries(source, entries)
		if err != nil {
			return res, err
		}
		res.IdentityEntries = len(sourceEntries)
		for _, a := range actors {
			if a.ID() == plan.from {
				continue
			}
			for _, id := range a.Identities() {
				otherEntryRefs[id] = append(otherEntryRefs[id], a.ID())
			}
		}
	}

	// State recognition is computed before the graph write. On the first
	// apply it resolves the pre-remint actor with findActor (bare, exact,
	// or handle) — no EnsureActor/bare-agent guard is involved. On the
	// idempotent source-absent path the explicit --from id and bare final
	// slug are recognized even though the source no longer resolves.
	st, _, err := ReadState()
	if err != nil {
		return res, err
	}
	stateChange, err := remintStateChange(c, plan, sourceFound, repair, st.Actor)
	if err != nil {
		return res, err
	}
	res.StateFile = stateChange

	if in.DryRun {
		return res, nil
	}

	mutations := make([]map[string]any, 0, 8)
	if sourceFound && !repair {
		// Target creation: preserve the source's actor_type, name,
		// description and instance_of, then attach the human owner and
		// the re-keyed identity entries. The target gets its own
		// deterministic IdentityEntry ids, so later handle declarations
		// upsert instead of duplicating.
		targetAdds := remintTargetAdds(plan, source)
		for _, entry := range sourceEntries {
			targetAdds = append(targetAdds,
				identityEntryAdds(plan.to, entry.Handle(), entry.Context())...)
		}
		mutations = append(mutations, woqlAnd(targetAdds...))
	} else if repair {
		// Repair: the existing target keeps its own identity (the
		// creation branch never runs); only the reborn source's identity
		// entries re-key to it — the deterministic target-shaped ids
		// upsert, so a target that already carries them dedupes.
		entryAdds := make([]map[string]any, 0, 2*len(sourceEntries))
		for _, entry := range sourceEntries {
			entryAdds = append(entryAdds,
				identityEntryAdds(plan.to, entry.Handle(), entry.Context())...)
		}
		if len(entryAdds) > 0 {
			mutations = append(mutations, woqlAnd(entryAdds...))
		}
	}
	if res.Sessions > 0 {
		sv := woqlNodeVar("RS")
		mutations = append(mutations, woqlAnd(
			woqlTriple(sv, woqlNodeConst("actor"), woqlValueNode(plan.from)),
			woqlDeleteTripleVar(sv, "actor", woqlValueNode(plan.from)),
			woqlAddTripleVar(sv, "actor", woqlValueNode(plan.to)),
		))
	}
	if res.Activities > 0 {
		av := woqlNodeVar("RA")
		mutations = append(mutations, woqlAnd(
			woqlTriple(av, woqlNodeConst("actors"), woqlValueNode(plan.from)),
			woqlDeleteTripleVar(av, "actors", woqlValueNode(plan.from)),
			woqlAddTripleVar(av, "actors", woqlValueNode(plan.to)),
		))
	}
	if res.Actors > 0 {
		// Children keep their ids; only their tenancy edge moves, and it
		// moves to the human owner — never to the non-human target.
		ov := woqlNodeVar("RO")
		mutations = append(mutations, woqlAnd(
			woqlTriple(ov, woqlNodeConst("operated_by"), woqlValueNode(plan.from)),
			woqlDeleteTripleVar(ov, "operated_by", woqlValueNode(plan.from)),
			woqlAddTripleVar(ov, "operated_by", woqlValueNode(plan.ownerID)),
		))
	}
	if sourceFound {
		for _, entry := range sourceEntries {
			if len(otherEntryRefs[entry.ID()]) > 0 {
				// Another actor still references this entry: deleting it
				// would dangle that actor. The source's own edge goes
				// away with the source; the shared document stays valid.
				continue
			}
			mutations = append(mutations, remintDeleteSubject(entry.ID(), "RI"))
		}
		mutations = append(mutations, remintDeleteSubject(plan.from, "RD"))
		// Repair against a qualified target with an empty operated_by:
		// the one target field the repair may write.
		if repair && targetNeedsOwner {
			mutations = append(mutations,
				woqlAddTriple(plan.to, "operated_by", woqlValueNode(plan.ownerID)))
		}
	} else if targetNeedsOwner {
		mutations = append(mutations,
			woqlAddTriple(plan.to, "operated_by", woqlValueNode(plan.ownerID)))
	}

	if len(mutations) > 0 {
		guards := make([]map[string]any, 0, 2)
		if sourceFound && repair {
			// Repair: both endpoints must still exist when the
			// transaction lands; either concurrent change aborts the
			// whole write.
			guards = append(guards,
				woqlTriple(woqlNodeConst(plan.from), woqlNodeConst("rdf:type"),
					woqlValueNode("@schema:Actor")),
				woqlTriple(woqlNodeConst(plan.to), woqlNodeConst("rdf:type"),
					woqlValueNode("@schema:Actor")),
			)
		} else if sourceFound {
			// The source must still exist and the target must still be
			// absent when the transaction lands; either concurrent change
			// aborts the whole write instead of merging/overwriting.
			guards = append(guards,
				woqlTriple(woqlNodeConst(plan.from), woqlNodeConst("rdf:type"),
					woqlValueNode("@schema:Actor")),
				woqlNot(woqlTriple(woqlNodeConst(plan.to), woqlNodeConst("rdf:type"),
					woqlValueNode("@schema:Actor"))),
			)
		} else {
			guards = append(guards,
				woqlTriple(woqlNodeConst(plan.to), woqlNodeConst("rdf:type"),
					woqlValueNode("@schema:Actor")))
		}
		query := woqlAnd(append(guards, woqlOr(mutations...))...)
		inserts, err := c.WoqlUpdateCounted(query, "aglog",
			fmt.Sprintf("actor remint: %s -> %s", plan.from, plan.to))
		if err != nil {
			return res, err
		}
		// WoqlUpdateCounted reports inserts only. A repair can legitimately
		// be delete-only (a reference-less source) or duplicate-only (the
		// target already carries the re-keyed identity entries), so the
		// inserts count is not a no-op signal there. The repair guards
		// already require both endpoints to exist when the transaction
		// lands; a fresh re-mint still creates the target, so an insert
		// count of zero means a concurrent change.
		if sourceFound && !repair && inserts == 0 {
			return res, fmt.Errorf(
				"actor remint made no graph changes; %s or %s changed concurrently",
				plan.from, plan.to)
		}
	}

	// Graph is committed. A state-file failure is reported as such; the
	// source-absent re-run is the idempotent repair path.
	if stateChange {
		st.Actor = plan.to
		if err := WriteState(st); err != nil {
			return res, fmt.Errorf(
				"actor re-mint graph commit succeeded, but updating %s failed: %w (re-run the same command to repair the state file)",
				StateFile, err)
		}
	}
	return res, nil
}

// remintSourceEntries resolves the source's identities references to their
// documents, preserving the source set order and rejecting dangling
// references rather than silently dropping identity data.
func remintSourceEntries(source Actor, entries []IdentityEntry) ([]IdentityEntry, error) {
	byID := make(map[string]IdentityEntry, len(entries))
	for _, e := range entries {
		byID[e.ID()] = e
	}
	seen := make(map[string]bool, len(source.Identities()))
	out := make([]IdentityEntry, 0, len(source.Identities()))
	for _, id := range source.Identities() {
		if seen[id] {
			continue
		}
		seen[id] = true
		entry, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("re-mint source %s references missing IdentityEntry %s", source.ID(), id)
		}
		out = append(out, entry)
	}
	return out, nil
}

// remintTargetAdds builds the target's complete Actor document as inline
// triples. The target does not exist yet (the transaction guard enforces
// that), so every required and optional property can be written directly.
func remintTargetAdds(plan remintIDPlan, source Actor) []map[string]any {
	adds := []map[string]any{
		woqlAddTriple(plan.to, "rdf:type", woqlValueNode("@schema:Actor")),
		woqlAddTriple(plan.to, "name", woqlLiteral(source.Name())),
		woqlAddTriple(plan.to, "actor_type", woqlLiteral(source.ActorType())),
		woqlAddTriple(plan.to, "operated_by", woqlValueNode(plan.ownerID)),
	}
	if source.Description() != "" {
		adds = append(adds, woqlAddTriple(plan.to, "description", woqlLiteral(source.Description())))
	}
	if source.InstanceOf() != "" {
		adds = append(adds, woqlAddTriple(plan.to, "instance_of", woqlValueNode(source.InstanceOf())))
	}
	return adds
}

// remintDeleteSubject deletes every triple of one document, set-at-a-time.
// It is used for the source actor and for unshared old IdentityEntry
// documents; the engine's referential-integrity check is the backstop for
// any reference this plan did not rewrite.
func remintDeleteSubject(id, varPrefix string) map[string]any {
	p := woqlNodeVar(varPrefix + "P")
	v := woqlValueVar(varPrefix + "V")
	return woqlAnd(
		woqlTriple(woqlNodeConst(id), p, v),
		map[string]any{"@type": "DeleteTriple",
			"subject":   woqlNodeConst(id),
			"predicate": p,
			"object":    v})
}

// remintStateChange applies the state-file recognition rules. The caller
// has already established whether the source exists in the graph this
// call is operating on.
func remintStateChange(c *Client, plan remintIDPlan, sourceFound, repair bool, stateActor string) (bool, error) {
	if stateActor == "" {
		return false, nil
	}
	if sourceFound {
		resolved, err := findActor(c, stateActor)
		if err != nil {
			if repair && errors.Is(err, errAmbiguousActor) {
				shared, sharedErr := actorHandleSharedBy(c, stateActor, plan.from, plan.to)
				if sharedErr != nil {
					return false, sharedErr
				}
				if shared {
					// The repair deletes the source; a handle carried
					// only by source and target then resolves to the
					// surviving target, so the state file stays valid.
					return false, nil
				}
			}
			return false, err
		}
		return resolved == plan.from, nil
	}
	if stateActor == plan.to {
		return false, nil // already repaired
	}
	if stateActor == plan.from || stateActor == plan.sourceSlug {
		return true, nil
	}
	resolved, err := findActor(c, stateActor)
	if err != nil {
		return false, err
	}
	return resolved == plan.to, nil
}

// actorHandleSharedBy reports whether handle is carried by exactly the
// from and to actors (and no third actor). Repair mode uses it to
// recognize the one safe ambiguity: after the source is deleted, the
// shared handle resolves to the surviving target.
func actorHandleSharedBy(c *Client, handle, from, to string) (bool, error) {
	if handle == "" || strings.HasPrefix(handle, "Actor/") || strings.Contains(handle, "/") {
		return false, nil
	}
	slug := Slugify(handle)
	if slug == "" {
		return false, nil
	}
	entries, err := c.IdentityEntries()
	if err != nil {
		return false, err
	}
	byID := make(map[string]IdentityEntry, len(entries))
	for _, e := range entries {
		byID[e.ID()] = e
	}
	actors, err := c.Actors()
	if err != nil {
		return false, err
	}
	matches := make(map[string]bool, 2)
	for _, a := range actors {
		for _, ref := range a.Identities() {
			if e, ok := byID[ref]; ok && Slugify(e.Handle()) == slug {
				matches[a.ID()] = true
				break
			}
		}
	}
	return len(matches) == 2 && matches[from] && matches[to], nil
}

// --- CLI -----------------------------------------------------------------------

// actorRemintCmd implements `aglog actor remint --from Actor/<slug> --to
// Actor/<owner-slug>/<agent-slug> [--dry-run]`.
func actorRemintCmd(args []string) error {
	fs := flag.NewFlagSet("actor remint", flag.ExitOnError)
	from := fs.String("from", "", "legacy source actor id (Actor/<slug>)")
	to := fs.String("to", "", "owner-qualified target actor id (Actor/<owner-slug>/<agent-slug>)")
	dryRun := fs.Bool("dry-run", false, "validate and report the rewrite without writing graph or state")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: aglog actor remint --from Actor/<slug> --to Actor/<owner-slug>/<agent-slug> [--dry-run]")
	}
	res, err := RemintActor(NewClient(LoadConfig()), RemintInput{
		From: *from, To: *to, DryRun: *dryRun,
	})
	if err != nil {
		return err
	}

	// Keep the domain result's stable fields, and on a dry run expose the
	// explicit state_file_would_change spelling requested by the CLI
	// contract. The underlying StateFile semantics are identical.
	out := struct {
		From                 string `json:"from"`
		To                   string `json:"to"`
		Sessions             int    `json:"sessions"`
		Activities           int    `json:"activities"`
		Actors               int    `json:"actors"`
		IdentityEntries      int    `json:"identity_entries"`
		StateFile            bool   `json:"state_file"`
		StateFileWouldChange *bool  `json:"state_file_would_change,omitempty"`
		DryRun               bool   `json:"dry_run"`
		Repair               bool   `json:"repair"`
	}{
		From: res.From, To: res.To, Sessions: res.Sessions,
		Activities: res.Activities, Actors: res.Actors,
		IdentityEntries: res.IdentityEntries, StateFile: res.StateFile,
		DryRun: res.DryRun, Repair: res.Repair,
	}
	if res.DryRun {
		would := res.StateFile
		out.StateFileWouldChange = &would
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
