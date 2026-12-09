package internal

import (
	"regexp"
	"sort"
	"time"
)

// KnowledgeOptions is the /knowledge filter set (spec §3.2). Every field is
// optional; the zero value is the All-Projects, all-time, unfiltered read.
// All non-zero filters are pushed into the WOQL query — CollectKnowledge
// never post-filters in Go.
type KnowledgeOptions struct {
	ProjectID string // knowledge discovered in an activity whose session has this project
	ConceptID string // knowledge whose about set contains this concept
	ActorID   string // knowledge discovered in an activity whose actors set contains this actor
	Days      int    // 0 = all time; >0 keeps knowledge with at >= now-Days
	Query     string // case-insensitive literal substring over statement/detail
	Ref       string // "" = head; else a commit id pinning the read (M2.12)
}

// KnowledgeItem is one /knowledge element: the complete raw Knowledge
// document plus the derived `project` and `actors` context. It is a map (not
// a struct) so every current and future schema field survives verbatim; the
// two derived keys are added on top.
type KnowledgeItem map[string]any

// knowledgeRow is one WOQL solution (or one fixture row): the knowledge
// document plus its discovered_in activity and that activity's session, when
// the optional context chain resolved. activity/session are nil for
// knowledge without discovered_in (or with a dangling chain).
type knowledgeRow struct {
	doc      map[string]any
	activity map[string]any
	session  map[string]any
}

// woqlReadDocument binds a document's full body to docVar. Used for the
// Knowledge document itself and for the derived activity/session context.
func woqlReadDocument(idVar, docVar string) map[string]any {
	return map[string]any{"@type": "ReadDocument",
		"identifier": woqlNodeVar(idVar), "document": woqlValueVar(docVar)}
}

// woqlOptional makes a sub-query optional: when it fails, the enclosing
// solution survives with the sub-query's variables unbound (probed on
// 12.1.0-rc5 — the Optional AST node is accepted and leaves bindings nil).
func woqlOptional(query map[string]any) map[string]any {
	return map[string]any{"@type": "Optional", "query": query}
}

// woqlRegexp builds the native PCRE predicate. result is REQUIRED by the
// 12.1 WOQL schema (the class reference marks it optional, but rc5 rejects a
// Regexp without it — probed live). A leading (?i) makes the match
// case-insensitive; regexp.QuoteMeta keeps q a literal substring.
func woqlRegexp(pattern, stringVar, resultVar string) map[string]any {
	return map[string]any{"@type": "Regexp",
		"pattern": woqlLiteral(pattern),
		"string":  woqlDataVar(stringVar),
		"result":  woqlDataVar(resultVar)}
}

// validateKnowledgeQueryText rejects q values that must not reach the engine.
// NUL is the observed breaker: it is valid URL/JSON data but terminates the
// PCRE pattern's C string in TerminusDB, which answers HTTP 500. The other
// ASCII control characters are rejected with it — a single-line search
// parameter has no legitimate use for them and the regex path is the wrong
// place to discover which ones the engine tolerates. The HTTP layer maps
// errUnsafeKnowledgeQuery to 400 bad_request.
func validateKnowledgeQueryText(q string) error {
	for _, r := range q {
		if r == 0 {
			return sentinelErrorf(errUnsafeKnowledgeQuery, "q must not contain NUL")
		}
		if r < 0x20 || r == 0x7f {
			return sentinelErrorf(errUnsafeKnowledgeQuery, "q must not contain control characters")
		}
	}
	return nil
}

// knowledgeTextFilter is q's native pushdown: a case-insensitive literal
// substring over statement OR detail. The two Or branches bind distinct
// variables, so a document matching both fields produces two solutions —
// buildKnowledgeItems dedupes by id. Regexp is the engine's native PCRE
// predicate; it is a scan, not an index-backed full-text search (spec §3.2
// documents the limitation), but the filter executes in the database and no
// candidate rows cross the wire.
func knowledgeTextFilter(q string) map[string]any {
	pattern := "(?i)" + regexp.QuoteMeta(q)
	return woqlOr(
		woqlAnd(
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("statement"), woqlValueVar("Stmt")),
			woqlRegexp(pattern, "Stmt", "QStmt")),
		woqlAnd(
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("detail"), woqlValueVar("Detail")),
			woqlRegexp(pattern, "Detail", "QDetail")),
	)
}

// knowledgeWoqlQuery builds the single /knowledge pattern query:
//
//   - every Knowledge document, with its full body bound to Doc;
//   - an OPTIONAL discovered_in → activity → session chain binding ADoc /
//     SDoc for the derived context (optional so knowledge without
//     discovered_in is still returned by the All-Projects read);
//   - project / actor / concept / days / q conditions appended only when
//     requested, all inside the database query;
//   - the days window via the shared woqlAtAfter cutoff (typed xsd:dateTime
//     Gte, identical semantics to /graph and /timeline).
//
// project and actor filters make the discovered_in chain mandatory: a
// knowledge with no activity cannot satisfy them. Derived actors come from
// ADoc's actors set; derived project comes from SDoc's project.
func knowledgeWoqlQuery(opts KnowledgeOptions, cutoff string) map[string]any {
	derived := woqlOptional(woqlAnd(
		woqlTriple(woqlNodeVar("D"), woqlNodeConst("discovered_in"), woqlValueVar("A")),
		woqlReadDocument("A", "ADoc"),
		woqlOptional(woqlAnd(
			woqlTriple(woqlNodeVar("A"), woqlNodeConst("session"), woqlValueVar("S")),
			woqlReadDocument("S", "SDoc"),
		)),
	))
	conds := []map[string]any{derived}
	if opts.ProjectID != "" {
		conds = append(conds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("discovered_in"), woqlValueVar("A")),
			woqlTriple(woqlNodeVar("A"), woqlNodeConst("session"), woqlValueVar("S")),
			woqlTriple(woqlNodeVar("S"), woqlNodeConst("project"), woqlValueNode(opts.ProjectID)))
	}
	if opts.ActorID != "" {
		conds = append(conds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("discovered_in"), woqlValueVar("A")),
			woqlTriple(woqlNodeVar("A"), woqlNodeConst("actors"), woqlValueNode(opts.ActorID)))
	}
	if opts.ConceptID != "" {
		conds = append(conds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("about"), woqlValueNode(opts.ConceptID)))
	}
	if cutoff != "" {
		conds = append(conds, woqlAtAfter(cutoff))
	}
	if opts.Query != "" {
		conds = append(conds, knowledgeTextFilter(opts.Query))
	}
	return woqlDocBranch("Knowledge", conds...)
}

// CollectKnowledge runs the /knowledge read: exactly one WOQL request, with
// the ref pin applied through the commit-addressed path (the same
// local/commit/<id> form the other revision-aware reads use). Results are
// assembled into full-document-plus-derived-context items and sorted
// newest-first by the parsed `at` instant (at desc, id ascending tiebreak) —
// deterministic across calls and independent of WOQL solution order. q is
// validated before any engine call: a NUL/control character answers
// errUnsafeKnowledgeQuery (HTTP 400) rather than reaching PCRE.
func CollectKnowledge(c *Client, opts KnowledgeOptions) ([]KnowledgeItem, error) {
	if err := validateKnowledgeQueryText(opts.Query); err != nil {
		return nil, err
	}
	cutoff := ""
	if opts.Days > 0 {
		cutoff = timeNowUTCAddDays(-opts.Days)
	}
	query := knowledgeWoqlQuery(opts, cutoff)
	var bindings []map[string]any
	var err error
	if opts.Ref == "" {
		bindings, err = c.Woql(query)
	} else {
		bindings, err = c.WoqlAt(query, "local/commit/"+opts.Ref)
	}
	if err != nil {
		return nil, err
	}
	rows := make([]knowledgeRow, 0, len(bindings))
	for _, b := range bindings {
		doc, ok := b["Doc"].(map[string]any)
		if !ok {
			continue
		}
		row := knowledgeRow{doc: doc}
		if a, ok := b["ADoc"].(map[string]any); ok {
			row.activity = a
		}
		if s, ok := b["SDoc"].(map[string]any); ok {
			row.session = s
		}
		rows = append(rows, row)
	}
	return buildKnowledgeItems(rows), nil
}

// buildKnowledgeItems is the pure assembly step (shared with the fixture
// renderer): full document + derived project/actors, deduped by id, sorted
// deterministically. Derived actors are sorted ascending so the wire array
// is stable even if the engine returns a Set in storage order.
func buildKnowledgeItems(rows []knowledgeRow) []KnowledgeItem {
	byID := make(map[string]KnowledgeItem, len(rows))
	for _, row := range rows {
		if row.doc == nil {
			continue
		}
		id := idOf(row.doc)
		if _, seen := byID[id]; seen {
			continue
		}
		item := make(KnowledgeItem, len(row.doc)+2)
		for k, v := range row.doc {
			item[k] = v
		}
		project := ""
		if row.session != nil {
			project = str(row.session, "project")
		}
		actors := make([]string, 0)
		if row.activity != nil {
			// The live engine decodes JSON arrays as []any; the fixture
			// renderer feeds model.Raw() maps, whose id lists are []string.
			// Accept both so the same pure builder serves both paths.
			switch v := row.activity["actors"].(type) {
			case []any:
				actors = append(actors, idList(row.activity, "actors")...)
			case []string:
				actors = append(actors, v...)
			}
		}
		sort.Strings(actors)
		item["project"] = project
		item["actors"] = actors
		byID[id] = item
	}
	out := make([]KnowledgeItem, 0, len(byID))
	for _, item := range byID {
		out = append(out, item)
	}
	newestFirst(out)
	return out
}

// newestFirst orders knowledge items in place by parsed `at` instant
// descending (newest first), with an ascending @id tiebreak for equal
// instants. RFC3339 fractional seconds compare chronologically, not
// lexically ("12:00:00.500Z" is later than "12:00:00Z"). Malformed
// timestamps sort after valid ones, then lexically, so the order is total
// and deterministic.
func newestFirst(out []KnowledgeItem) {
	sort.Slice(out, func(i, j int) bool {
		ati, atj := str(out[i], "at"), str(out[j], "at")
		ti, erri := time.Parse(time.RFC3339, ati)
		tj, errj := time.Parse(time.RFC3339, atj)
		switch {
		case erri == nil && errj == nil:
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
		case erri == nil:
			return true // valid timestamps sort ahead of malformed ones
		case errj == nil:
			return false
		case ati != atj:
			return ati > atj // both malformed: lexical, deterministic
		}
		return idOf(out[i]) < idOf(out[j]) // deterministic id tiebreak
	})
}
