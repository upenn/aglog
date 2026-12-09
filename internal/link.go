package internal

import (
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
)

// ErrInvalidSubject marks a link subject class that is structural and not
// curatable (currently ModelUsage). The Desktop API maps this to
// 400 invalid_subject; the CLI prints the exact message.
var ErrInvalidSubject = errors.New("invalid subject")

// predicateCardinality: true = Set (append, dedup), false = single-valued (overwrite).
// Covers every edge the schema defines that is curatable post-hoc, including
// Session.actor + Activity.actors (Task 18g — "actor" replaced "agent"),
// Session.parent (18f) and the three Repository edges (18e):
// Session.repository / Artifact.repository (single), Project.repositories (Set).
// co_mention (migration 004) is the Project↔Project provenance edge derived
// when one write mentions 2+ projects — Set-typed like every derived/coded
// relation, curatable post-hoc like the rest. Migration 007 adds the
// external-object `references` Set (Activity→Artifact, Knowledge→Artifact,
// Artifact→Artifact); `part_of` was already single-valued for
// Activity→Activity and now also covers Artifact→Artifact containment.
// The distinct link.rel strings are 17 with `references` (part_of was
// already one of the 16).
var predicateCardinality = map[string]bool{
	"mentions": true, "produced": true, "related_to": true, "about": true,
	"actors":     true,
	"co_mention": true,
	"references": true,
	"part_of":    false, "supersedes": false, "discovered_in": false,
	"project": false, "session": false, "actor": false,
	"parent": false, "repository": false, "repositories": true,
}

func predicateList() []string {
	var ps []string
	for p := range predicateCardinality {
		ps = append(ps, p)
	}
	sort.Strings(ps)
	return ps
}

func allowedPredicates() string {
	return strings.Join(predicateList(), ", ")
}

// ApplyLink mutates one edge on an existing document — single implementation
// shared by the CLI (`aglog link`) and the Desktop API (POST /api/v1/link).
// Returns "linked" or "already_linked". Errors on unknown predicate or
// missing subject/object.
//
// Atomicity (plan Task 18d): the mutation is ONE WoqlUpdate — a single
// /api/woql transaction — never a document read-modify-write. Set-typed
// predicates append via AddTriple (the store dedupes Set edges, so a
// duplicate add is a no-op, not an error); single-valued predicates are
// replaced by one Or(delete-current-then-add, add-when-absent) transaction.
// Concurrent links to the same subject therefore cannot lose updates.
func ApplyLink(c *Client, subject, pred, object, author string) (string, error) {
	isSet, ok := predicateCardinality[pred]
	if !ok {
		return "", sentinelErrorf(ErrPredicateNotAllowed, "unknown predicate %q (allowed: %s)", pred, allowedPredicates())
	}
	doc, found, err := c.GetOne(subject)
	if err != nil {
		return "", err
	}
	if !found {
		return "", sentinelErrorf(ErrNotFound, "subject %s not found", subject)
	}
	// ModelUsage is a structural usage record, not a curatable graph
	// subject: rewiring it would corrupt the provider/model/session
	// telemetry. Reject it before reading the object or issuing a write.
	if typeOf(doc) == "ModelUsage" {
		return "", sentinelErrorf(ErrInvalidSubject, "ModelUsage is not a valid link subject")
	}
	if _, found, err := c.GetOne(object); err != nil {
		return "", err
	} else if !found {
		return "", sentinelErrorf(ErrNotFound, "object %s not found", object)
	}
	if author == "" {
		if st, ok, _ := ReadState(); ok && st.Actor != "" {
			author = st.Actor
		}
	}
	if author == "" {
		author = "aglog"
	}
	var query map[string]any
	if isSet {
		for _, e := range idList(doc, pred) {
			if e == object {
				return "already_linked", nil
			}
		}
		// Add one edge. If a concurrent agent added this same edge after our
		// read, the store dedupes it (inserts:0) — no error either way.
		query = woqlAddTriple(subject, pred, woqlValueNode(object))
	} else {
		query = woqlReplaceLink(subject, pred, object)
	}
	if err := c.WoqlUpdate(query, author, fmt.Sprintf("link %s %s %s", subject, pred, object)); err != nil {
		return "", err
	}
	return "linked", nil
}

// woqlReplaceLink is the single atomic replacement for a single-valued
// predicate: one /api/woql transaction that deletes the current edge (if
// any) and adds the new one. Branch 1 fires when a value exists (bind it,
// delete it, add the new one); branch 2 when none exists. The branches are
// mutually exclusive within the transaction, so exactly one edge remains.
// Probed: existing→new yields deletes:1 inserts:1; unchanged value yields
// 0/0 (net no-op, no error); cardinality is schema-checked per transaction,
// so the subject can never end up with two values.
func woqlReplaceLink(subject, pred, object string) map[string]any {
	delBranch := woqlAnd(
		woqlTriple(woqlNodeConst(subject), woqlNodeConst(pred), woqlNodeVar("Old")),
		woqlDeleteTriple(subject, pred, woqlValueVar("Old")),
		woqlAddTriple(subject, pred, woqlValueNode(object)))
	addBranch := woqlAnd(
		woqlNot(woqlTriple(woqlNodeConst(subject), woqlNodeConst(pred), woqlNodeVar("Any"))),
		woqlAddTriple(subject, pred, woqlValueNode(object)))
	return woqlOr(delBranch, addBranch)
}

// CmdLink adds one edge between existing documents.
func CmdLink(args []string) error {
	fs := flag.NewFlagSet("link", flag.ExitOnError)
	authorFlag := fs.String("author", "", "commit author (default: current session agent)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 3 {
		return errors.New("usage: aglog link <subject-id> <predicate> <object-id>")
	}
	subject, pred, object := rest[0], rest[1], rest[2]
	result, err := ApplyLink(NewClient(LoadConfig()), subject, pred, object, *authorFlag)
	if err != nil {
		return err
	}
	if result == "already_linked" {
		fmt.Printf("already linked %s --%s--> %s\n", subject, pred, object)
		return nil
	}
	fmt.Printf("linked %s --%s--> %s\n", subject, pred, object)
	return nil
}
