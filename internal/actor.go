package internal

// Actor identity & tenancy (migration 006) — the write-path resolution
// surface and the operator commands.
//
// IDENTITY HANDLES: an actor may be known by more than one handle
// depending on the development context (GitHub login, local username,
// PennKey, model name, ...). Actor.identities Set<IdentityEntry> is the
// resolution surface: a write declaring ANY known handle attaches to the
// SAME actor node — one node per person (findActor). `name` stays the
// display label.
//
// TENANCY: an agent runs in a human's context — "agent X of user A" ≠
// "agent X of user B". Owned agent ids are minted owner-qualified
// (Actor/<owner-slug>/<agent-slug>, normalize.go OwnedActorID) with
// operated_by → the human owner; the same-named agent under a different
// owner is a DIFFERENT node, and re-declaration upserts onto the same one.
//
// ADOPTION: the pre-tenancy world's tenant-less agent actors (Actor/hermes
// on the dogfood DB) are adopted by an explicit operator move — either
// AGLOG_ADOPT_OWNER at `aglog migrate 006` time (the adoption rides the
// migration) or `aglog actor adopt --owner <name>` (the same state-checked
// step as a standalone command: rehearsal and repair vehicle). Ids minted
// before 006 keep their legacy shape — the node is the identity; tenancy
// is carried by the operated_by edge, never by re-minting.

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

// errAmbiguousActor marks a handle carried by two or more distinct
// actors. It is a safe pre-write refusal; callers may use errors.Is to
// recognize it (repair mode resolves the one safe source/target case).
var errAmbiguousActor = errors.New("ambiguous actor handle")

// --- resolution (the write path's actor surface) ------------------------------

// findActor resolves a declared actor name onto the existing actor node —
// the migration-006 resolution surface (the findProject precedent). "" =
// no existing actor (the caller decides: refuse, or create with a type).
//
// Resolution order (normative — spec §3.2, operations.md §10):
//
//  1. exact id form (Actor/…, any depth): a GetOne of the id verbatim —
//     operator addressing (the resolveProjectArg precedent),
//  2. owner-qualified form "owner/agent" (exactly one interior slash):
//     the owned id Actor/<owner-slug>/<agent-slug> — structural, the
//     owner segment is slugified, NOT handle-resolved (a bare qualified
//     declaration addresses; it never falls through to tenant-less
//     resolution, so a shared agent name cannot cross owner boundaries),
//  3. tenant-less slug id Actor/<slug> (the exact identity — the legacy
//     shape and the human shape),
//  4. identity handles: any actor whose identities carry a handle that
//     slugifies to the declared slug attaches the write to that node.
//
// Case differences collapse through Slugify's casefold ("Hermes" and
// "hermes" are one declared name; "KJ4TBT" and "kj4tbt" are one handle).
// A handle owned by TWO DISTINCT actors is ambiguous: an error listing
// both candidates, before any write (the same actor carrying it in two
// contexts is fine — one node). Malformed names (multi-slash, empty
// slug) are refused by ActorID/OwnedActorID.
func findActor(c *Client, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("--actor requires a name")
	}
	// 1. exact id form — operator addressing, verbatim.
	if strings.HasPrefix(name, "Actor/") {
		_, found, err := c.GetOne(name)
		if err != nil {
			return "", err
		}
		if found {
			return name, nil
		}
		return "", nil
	}
	// 2. owner/agent — structural (the owner segment is slugified, not
	// handle-resolved; more than one interior slash is malformed).
	if strings.Contains(name, "/") {
		owner, agent, _ := strings.Cut(name, "/")
		if owner == "" || agent == "" || strings.Contains(agent, "/") {
			return "", fmt.Errorf("actor %q: the qualified form is owner/agent (one owner segment)", name)
		}
		id, err := OwnedActorID("Actor/"+Slugify(owner), agent)
		if err != nil {
			return "", err
		}
		_, found, err := c.GetOne(id)
		if err != nil {
			return "", err
		}
		if found {
			return id, nil
		}
		return "", nil
	}
	// 3. the tenant-less slug id — the exact identity.
	slug := Slugify(name)
	if slug == "" {
		return "", fmt.Errorf("actor name %q normalizes to an empty slug — an actor needs at least one letter or digit", name)
	}
	id := "Actor/" + slug
	_, found, err := c.GetOne(id)
	if err != nil {
		return "", err
	}
	if found {
		return id, nil
	}
	// 4. identity handles — ANY known handle resolves to its actor.
	return actorByHandleSlug(c, slug)
}

// actorByHandleSlug scans the identity surface (the findProject
// alias-scan shape): actors + their IdentityEntry documents, matching by
// handle slug. "" = no match; two DISTINCT actors carrying slug-equal
// handles is an ambiguity error listing both — before any write. A
// database without the IdentityEntry class (pre-006) answers an empty
// listing (probed): the scan finds nothing and resolves nothing.
func actorByHandleSlug(c *Client, slug string) (string, error) {
	entries, err := c.IdentityEntries()
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	actors, err := c.Actors()
	if err != nil {
		return "", err
	}
	entryByID := make(map[string]IdentityEntry, len(entries))
	for _, e := range entries {
		entryByID[e.ID()] = e
	}
	var matches []string
	for _, a := range actors {
		for _, ref := range a.Identities() {
			if e, ok := entryByID[ref]; ok && Slugify(e.Handle()) == slug {
				matches = append(matches, a.ID())
				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", sentinelErrorf(errAmbiguousActor,
			"actor handle %q is ambiguous — it belongs to %s (declare the Actor/<id> or owner/agent form)",
			slug, strings.Join(matches, ", "))
	}
}

// splitOwnerAgent reports the owner/agent split of a qualified
// declaration ("owner/agent", exactly one interior slash). The Actor/-
// prefixed id form is addressing, not a declaration; a malformed split
// reports ok=false (ActorID then refuses the slash instead of silently
// slug-collapsing a tenant-less id).
func splitOwnerAgent(name string) (owner, agent string, ok bool) {
	if strings.HasPrefix(name, "Actor/") || !strings.Contains(name, "/") {
		return "", "", false
	}
	owner, agent, _ = strings.Cut(name, "/")
	return owner, agent, owner != "" && agent != "" && !strings.Contains(agent, "/")
}

// resolveOwnerID resolves the owner declaration (any known handle) and
// enforces the mint-time owner rules: the owner must EXIST (tenancy
// never implicitly mints a human — create it with explicit provenance
// first) and must be actor_type=human (operated_by points at the human
// whose context the agent runs in).
func resolveOwnerID(c *Client, ownerName string) (string, error) {
	ownerID, err := findActor(c, ownerName)
	if err != nil {
		return "", err
	}
	if ownerID == "" {
		return "", fmt.Errorf("owner %q not found (tenancy never implicitly mints a human — create it first: aglog log --kind decide --summary <summary> --actor %s:human)",
			ownerName, ownerName)
	}
	if err := ownerMustBeHuman(c, ownerID, ownerName); err != nil {
		return "", err
	}
	return ownerID, nil
}

// ownerMustBeHuman enforces the human rule on an existing owner node.
func ownerMustBeHuman(c *Client, ownerID, ownerName string) error {
	doc, found, err := c.GetOne(ownerID)
	if err != nil {
		return err
	}
	if !found || typeOf(doc) != "Actor" {
		return fmt.Errorf("owner %q did not resolve to an Actor document", ownerName)
	}
	if str(doc, "actor_type") != "human" {
		return fmt.Errorf("owner %q is actor_type %q — operated_by must point at a human (the owner whose context the agent runs in; declare a human owner or adopt an existing human)",
			ownerName, str(doc, "actor_type"))
	}
	return nil
}

// ensureActor is the shared mint path (EnsureActor's and the write batch's
// addActor semantics, extended by migration 006):
//   - an EXISTING actor resolves by ANY known handle/name (findActor) and
//     is returned as-is — the node is the identity; its stored actor_type
//     is stable provenance,
//   - an ABSENT actor is created with the EXPLICIT actor_type (never by
//     omission), riding b's commit when b != nil, else its own POST with
//     the create-race recovery. A qualified "owner/agent" declaration
//     mints the owner-qualified id (Actor/<owner-slug>/<agent-slug>) with
//     operated_by → the resolved human owner, so the same-named agent
//     under different owners is a DIFFERENT node.
func ensureActor(c *Client, b *writeBatch, name, actorType string) (string, error) {
	id, err := findActor(c, name)
	if err != nil {
		return "", err
	}
	if id != "" {
		return id, nil
	}
	// Bare-agent guard (migration 008): once a legacy Actor/<slug> has
	// been re-minted, a declaration that would recreate that exact legacy
	// node must not silently fork the agent away from its owner-qualified
	// identity. This is deliberately narrow: it fires only for an
	// agent-typed declaration of the bare/exact legacy shape, and only
	// when a qualified Actor/<owner>/<slug> agent exists. Existing actors
	// (including handles), owner/agent declarations, humans and
	// automation are untouched.
	if err := guardLegacyAgentCreation(c, name, actorType); err != nil {
		return "", err
	}
	doc := map[string]any{"@type": "Actor", "actor_type": actorType}
	if owner, agent, qualified := splitOwnerAgent(name); qualified {
		ownerID, err := resolveOwnerID(c, owner)
		if err != nil {
			return "", err
		}
		if id, err = OwnedActorID(ownerID, agent); err != nil {
			return "", err
		}
		doc["@id"] = id
		doc["name"] = agent
		doc["operated_by"] = ownerID
	} else {
		if id, err = ActorID(name); err != nil {
			return "", err
		}
		doc["@id"] = id
		doc["name"] = name
	}
	if b != nil {
		b.add(doc)
		return id, nil
	}
	if _, err := c.Post([]map[string]any{doc}, "aglog", "ensure actor "+name, false); err != nil {
		if _, won := createRaceDoc(c, id, err); !won {
			return "", err
		}
	}
	return id, nil
}

// guardLegacyAgentCreation refuses to recreate a re-minted legacy
// Actor/<slug> as an agent when owner-qualified Actor/<owner>/<slug>
// agents exist. It runs only after findActor has failed, so a declaration
// that resolves to any existing actor (exact id or handle) is never
// blocked. The candidate shape is deliberately narrow:
//
//   - bare "hermes" (the normal write-path declaration), and
//   - exact "Actor/hermes" (which otherwise falls through to the
//     slash-form error).
//
// Owner/agent declarations, humans and automation are not candidates.
func guardLegacyAgentCreation(c *Client, name, actorType string) error {
	if actorType != "agent" {
		return nil
	}
	candidate, ok := legacyAgentCandidate(name)
	if !ok {
		return nil
	}
	// The caller already ran findActor; this second existence check keeps
	// the guard honest under a concurrent creator. A legacy actor that
	// exists is always allowed (the guard must not become a blanket ban).
	if _, found, err := c.GetOne(candidate); err != nil {
		return err
	} else if found {
		return nil
	}
	actors, err := c.Actors()
	if err != nil {
		return err
	}
	slug := strings.TrimPrefix(candidate, "Actor/")
	qualified := make([]string, 0, 2)
	for _, a := range actors {
		if a.ActorType() != "agent" {
			continue
		}
		parts := strings.Split(a.ID(), "/")
		if len(parts) == 3 && parts[0] == "Actor" && parts[1] != "" && parts[2] == slug {
			qualified = append(qualified, a.ID())
		}
	}
	if len(qualified) == 0 {
		return nil
	}
	sort.Strings(qualified)
	return fmt.Errorf(
		"actor %q would recreate legacy %s after re-mint; owner-qualified agent(s) exist: %s — declare owner/agent (for example %s) or an exact Actor/<owner>/<agent> id",
		name, candidate, strings.Join(qualified, ", "),
		strings.TrimPrefix(qualified[0], "Actor/"))
}

// legacyAgentCandidate returns the legacy Actor/<slug> id a declaration
// would create, when it has one of the two guarded shapes. A qualified
// owner/agent declaration is not a legacy candidate.
func legacyAgentCandidate(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "Actor/") {
		parts := strings.Split(name, "/")
		if len(parts) == 2 && parts[1] != "" {
			return name, true
		}
		return "", false
	}
	if strings.Contains(name, "/") {
		return "", false
	}
	id, err := ActorID(name)
	if err != nil {
		return "", false // the ordinary creation path reports the bad name
	}
	return id, true
}

// --- identity declaration ------------------------------------------------------

// identityEntryAdds builds the inline-creation triples of one IdentityEntry
// plus the actor's identities edge — a document is its triples, so the
// entry and its Set edge land in ONE transaction (the nameEntryAdds
// convention). Deterministic entry id (IdentityEntryID): re-declaring the
// same handle in the same context addresses the same entry.
func identityEntryAdds(actorID, handle, context string) []map[string]any {
	id := IdentityEntryID(actorID, handle, context)
	adds := []map[string]any{
		woqlAddTriple(id, "rdf:type", woqlValueNode("@schema:IdentityEntry")),
		woqlAddTriple(id, "handle", woqlLiteral(handle)),
	}
	if context != "" {
		adds = append(adds, woqlAddTriple(id, "context", woqlLiteral(context)))
	}
	return append(adds, woqlAddTriple(actorID, "identities", woqlValueNode(id)))
}

// actorIdentityCmd: `aglog actor identity --actor <actor> --handle <h>
// [--context <ctx>]` declares one identity handle for an existing actor
// (the actor resolves by ANY known handle — findActor). Idempotent by
// construction: the entry id is deterministic over (actor, handle,
// context) and the Set edge is insert-if-absent.
func actorIdentityCmd(args []string) error {
	fs := flag.NewFlagSet("actor identity", flag.ExitOnError)
	actor := fs.String("actor", "", "actor name, handle or Actor/<id> (required)")
	handle := fs.String("handle", "", "the identity handle (required)")
	context := fs.String("context", "", "the context the handle belongs to (github, local, pennkey, model, ...)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*actor)
	h := strings.TrimSpace(*handle)
	ctx := strings.TrimSpace(*context)
	if name == "" {
		return errors.New("actor identity: --actor is required")
	}
	if h == "" {
		return errors.New("actor identity: --handle is required")
	}
	c := NewClient(LoadConfig())
	actorID, err := findActor(c, name)
	if err != nil {
		return err
	}
	if actorID == "" {
		return fmt.Errorf("actor %q not found (identity handles attach to an existing actor — create it first: aglog log --kind decide --summary <summary> --actor %s:%s)",
			name, name, allowedActorTypes())
	}
	entryID := IdentityEntryID(actorID, h, ctx)
	message := fmt.Sprintf("actor identity: %s gains handle %q (context %q)", actorID, h, ctx)
	if _, found, err := c.GetOne(entryID); err != nil {
		return err
	} else if found {
		// The entry exists (a prior declaration of the same handle in the
		// same context); only the Set edge may be missing — attach it.
		return c.WoqlUpdate(woqlAnd(woqlAddTriple(actorID, "identities", woqlValueNode(entryID))), "aglog", message)
	}
	return c.WoqlUpdate(woqlAnd(identityEntryAdds(actorID, h, ctx)...), "aglog", message)
}

// --- adoption -------------------------------------------------------------------

// resolveAdoptionOwner resolves the designated adopting human and creates
// it with EXPLICIT human provenance when absent (an adoption that
// implicitly minted an agent owner would invert the tenancy edge). An
// existing owner must be human (ownerMustBeHuman).
func resolveAdoptionOwner(c *Client, ownerName string) (string, error) {
	ownerName = strings.TrimSpace(ownerName)
	if ownerName == "" {
		return "", errors.New("adoption requires an owner (AGLOG_ADOPT_OWNER or --owner)")
	}
	ownerID, err := findActor(c, ownerName)
	if err != nil {
		return "", err
	}
	if ownerID == "" {
		if ownerID, err = ActorID(ownerName); err != nil {
			return "", err
		}
		if _, err := c.Post([]map[string]any{{"@type": "Actor", "@id": ownerID, "name": ownerName,
			"actor_type": "human"}}, "aglog", "adoption owner: "+ownerName, false); err != nil {
			if _, won := createRaceDoc(c, ownerID, err); !won {
				return "", err
			}
		}
		return ownerID, nil
	}
	if err := ownerMustBeHuman(c, ownerID, ownerName); err != nil {
		return "", err
	}
	return ownerID, nil
}

// adoptTenantlessAgents attaches operated_by → ownerID on every
// tenant-less non-human actor — the pre-tenancy world (Actor/hermes on the
// dogfood DB; every actor minted before migration 006). Agents and
// automation run in a human's context; humans own, never are owned. ONE
// WOQL transaction, state-derived and idempotent: a re-run finds nothing
// tenant-less and writes nothing. Returns the number of adopted actors.
func adoptTenantlessAgents(c *Client, ownerID string) (int, error) {
	actors, err := c.Actors()
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, 4)
	for _, a := range actors {
		if a.OperatedBy() == "" && a.ActorType() != "human" {
			ids = append(ids, a.ID())
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	branches := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		branches = append(branches, woqlAnd(
			woqlTriple(woqlNodeConst(id), woqlNodeConst("rdf:type"), woqlValueNode("@schema:Actor")),
			woqlAddTriple(id, "operated_by", woqlValueNode(ownerID)),
		))
	}
	if err := c.WoqlUpdate(woqlOr(branches...), "aglog",
		fmt.Sprintf("actor adoption: %d tenant-less actor(s) -> %s", len(ids), ownerID)); err != nil {
		return 0, err
	}
	return len(ids), nil
}

// applyAdoption is the migration-006 adoption step: when AGLOG_ADOPT_OWNER
// designates the adopting human, every tenant-less agent actor gains
// operated_by → the owner (the owner created as an explicit human when
// absent). Without the env var the adoption is DEFERRED — the schema and
// the record still land (init ≡ migrate-to-head holds), and the repair is
// `aglog actor adopt --owner <name>`: the same state-checked step.
func applyAdoption(c *Client) error {
	owner := strings.TrimSpace(os.Getenv("AGLOG_ADOPT_OWNER"))
	if owner == "" {
		return nil
	}
	ownerID, err := resolveAdoptionOwner(c, owner)
	if err != nil {
		return fmt.Errorf("adoption (AGLOG_ADOPT_OWNER=%q): %w", owner, err)
	}
	_, err = adoptTenantlessAgents(c, ownerID)
	return err
}

// actorAdoptCmd: `aglog actor adopt --owner <human>` adopts every
// tenant-less agent actor to the designated human — the migration-006
// adoption as an explicit, re-runnable operator command (rehearsal on a
// clone; repair if the live run missed AGLOG_ADOPT_OWNER).
func actorAdoptCmd(args []string) error {
	fs := flag.NewFlagSet("actor adopt", flag.ExitOnError)
	owner := fs.String("owner", "", "the adopting human (name or any known handle; created as human when absent)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*owner) == "" {
		return errors.New("actor adopt: --owner is required")
	}
	c := NewClient(LoadConfig())
	ownerID, err := resolveAdoptionOwner(c, *owner)
	if err != nil {
		return err
	}
	n, err := adoptTenantlessAgents(c, ownerID)
	if err != nil {
		return err
	}
	if n == 0 {
		fmt.Printf("no tenant-less agent actors — %s already owns its context\n", ownerID)
	} else {
		fmt.Printf("adopted %d tenant-less agent actor(s) -> %s\n", n, ownerID)
	}
	return nil
}

// --- CLI dispatch ---------------------------------------------------------------

// CmdActor dispatches `aglog actor identity|adopt` — the two sanctioned
// operator moves of the actor identity model (the graph has no amend
// surface; the project precedents are `project rename`/`project merge`).
func CmdActor(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog actor identity --actor <actor> --handle <handle> [--context <context>] | adopt --owner <human> | remint --from Actor/<slug> --to Actor/<owner-slug>/<agent-slug> [--dry-run]")
	}
	switch args[0] {
	case "identity":
		return actorIdentityCmd(args[1:])
	case "adopt":
		return actorAdoptCmd(args[1:])
	case "remint":
		return actorRemintCmd(args[1:])
	default:
		return fmt.Errorf("unknown actor subcommand %q (allowed: identity|adopt|remint)", args[0])
	}
}
