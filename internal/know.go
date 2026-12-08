package internal

import (
	"errors"
	"flag"
	"fmt"
	"strings"
)

// CmdKnow records a durable lesson (Knowledge). discovered_in defaults to the
// current session's last activity.
func CmdKnow(args []string) error {
	fs := flag.NewFlagSet("know", flag.ExitOnError)
	about := fs.String("about", "", "comma-separated concept labels")
	detail := fs.String("detail", "", "detail payload: file path, or - for stdin")
	supersedes := fs.String("supersedes", "", "Knowledge id this replaces")
	in := fs.String("in", "", "Activity id this was discovered in (default: last logged activity)")
	// --references (migration 007): the external-object artifacts this
	// lesson is about. Validated to exist + be Artifacts before any write,
	// exactly like `aglog log --references`.
	references := fs.String("references", "", "comma-separated Artifact ids this knowledge is about (external-object edges; validated to exist)")
	at := fs.String("at", "", "explicit RFC3339 timestamp for the Knowledge (default: now; seeded replay preserves first at)")
	// --seed: the identity-derived Knowledge id (SeedKnowledgeID) — the
	// fixture/acceptance path (log's --seed twin: the same seed twice is
	// the SAME node).
	seed := fs.Bool("seed", false, "deterministic id from the lesson identity (acceptance/fixture path; re-running the same seed is a no-op)")
	// flag stops at the first non-flag argument, but the documented usage puts
	// the statement first (`aglog know "stmt" --about a,b`); move leading
	// positionals after the flags so both orders parse.
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		i++
	}
	args = append(args[i:], args[:i]...)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 || rest[0] == "" {
		return errors.New(`usage: aglog know "statement" [--about a,b] [--references id,...] [--at RFC3339]`)
	}
	statement := strings.TrimSpace(rest[0])

	// --at: validate/normalize before any write so an invalid timestamp
	// cannot leave a Knowledge or its about-concepts behind.
	explicitAt, err := parseAt(*at)
	if err != nil {
		return err
	}

	st, found, err := ReadState()
	if err != nil {
		return err
	}
	if found && st.Ended {
		return errEndedSession(st.SessionID)
	}
	actor := st.Actor
	if actor == "" {
		actor = "aglog"
	}

	c := NewClient(LoadConfig())
	// --references (migration 007): validate existence + Artifact type
	// BEFORE any write (the log --references rule) — a Knowledge
	// references edge must never point at a missing or wrong-type document.
	referenceIDs, err := validateArtifactReferences(c, splitCSV(*references))
	if err != nil {
		return err
	}
	// ONE commit per logical event (Task 18h): the about-concepts and the
	// Knowledge doc land together in a single array POST with the logical
	// message.
	b := newWriteBatchAt(c, explicitAt)
	aboutIDs, err := b.addConcepts(splitCSV(*about))
	if err != nil {
		return err
	}
	detailStr, err := readDetail(*detail)
	if err != nil {
		return err
	}

	doc := map[string]any{
		"@type":     "Knowledge",
		"statement": statement,
		"at":        b.timestamp(),
		"about":     aboutIDs, // required Set
	}
	if detailStr != "" {
		doc["detail"] = detailStr
	}
	if *supersedes != "" {
		doc["supersedes"] = *supersedes
	}
	if len(referenceIDs) > 0 {
		// references (migration 007): external-object artifacts this
		// knowledge is about. Explicit Set when non-empty; omitted when
		// empty (the log --references shape).
		doc["references"] = referenceIDs
	}
	disc := *in
	if disc == "" && found {
		disc = st.LastActivityID
	}
	if disc != "" {
		doc["discovered_in"] = disc
	}
	if *seed {
		doc["@id"] = SeedKnowledgeID(statement, aboutIDs)
	}

	id, err := b.flush(doc, actor, "know: "+truncate(statement, 80))
	if err != nil {
		return err
	}
	fmt.Println(id)
	return nil
}
