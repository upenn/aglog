package internal

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Finding is one actionable curation finding (Desktop API /review, spec §3.2).
type Finding struct {
	Kind               string  `json:"kind"`
	Subject            string  `json:"subject"`
	Label              string  `json:"label"`
	Hint               string  `json:"hint"`
	SuggestedPredicate *string `json:"suggested_predicate"`
	SuggestedObject    *string `json:"suggested_object"`
	Severity           string  `json:"severity"`
}

// ReviewFindings is the structured review report (Desktop API /review).
type ReviewFindings struct {
	GeneratedAt  string         `json:"generated_at"`
	WindowDays   int            `json:"window_days"`
	Counts       map[string]int `json:"counts"`
	ConceptUsage map[string]int `json:"concept_usage"`
	Findings     []Finding      `json:"findings"`
}

func sptr(s string) *string { return &s }

// Finding kinds (wire Finding.Kind values, spec §3.2 — unchanged).
const (
	KindOrphanConcept            = "orphan_concept"
	KindKnowledgeWithoutConcepts = "knowledge_without_concepts"
	KindActivityWithoutMentions  = "activity_without_mentions"
	KindActivityWithoutOutcome   = "activity_without_outcome"
	KindStaleProject             = "stale_project"
)

// FindingData is one findings-as-data row: the decision-rule output for one
// document, BEFORE any presentation (plan Task 18c). Two producers yield this
// shape: the reference WOQL queries (production, against the live DB) and
// FindingsFromDocs (in-memory, over typed slices — the fixture path, no
// server). The renderer consumes rows; it never re-decides a finding.
type FindingData struct {
	Kind    string
	Subject string
	Label   string // raw label: concept label, knowledge statement, activity summary, project name
}

// FetchReviewDocs gathers the five document types the review computation
// needs, pinned to ref ("" = head).
func FetchReviewDocsAt(c *Client, ref string) (projects []Project, sessions []Session, activities []Activity,
	knowledge []Knowledge, concepts []Concept, err error) {
	if projects, err = listAsAt(c, "Project", parseProject, ref); err != nil {
		return
	}
	if sessions, err = listAsAt(c, "Session", parseSession, ref); err != nil {
		return
	}
	if activities, err = listAsAt(c, "Activity", parseActivity, ref); err != nil {
		return
	}
	if knowledge, err = listAsAt(c, "Knowledge", parseKnowledge, ref); err != nil {
		return
	}
	if concepts, err = listAsAt(c, "Concept", parseConcept, ref); err != nil {
		return
	}
	return
}

// FetchReviewDocs gathers the five document types at head.
func FetchReviewDocs(c *Client) (projects []Project, sessions []Session, activities []Activity,
	knowledge []Knowledge, concepts []Concept, err error) {
	return FetchReviewDocsAt(c, "")
}

// --- Reference queries (the decision rules, exactly once) ---

// Reference query identity: the pinned AglogQuery document name/version.
// The stale_project query carries the sole parameter, the WOQL variable
// "Cutoff"; implementations bind it as a typed xsd:dateTime (never a
// lexical string).
const (
	ReviewQueryName    = "review-findings"
	ReviewQueryVersion = 3
	ReviewQueryCutoff  = "Cutoff"
)

// orphanConceptQuery: a Concept with no mentions edge (from any Activity),
// no about edge (from any Knowledge), and no children (migration 009: a
// concept another concept is parented under is curated structure, not an
// orphan — the minted-umbrella class would otherwise flag forever). Not
// provides no bindings, so the negations are pure existence filters over
// the already-bound concept.
func orphanConceptQuery() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("C"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Concept")),
		woqlTriple(woqlNodeVar("C"), woqlNodeConst("label"), woqlValueVar("Label")),
		woqlNot(woqlTriple(woqlNodeVar("A"), woqlNodeConst("mentions"), woqlNodeVar("C"))),
		woqlNot(woqlTriple(woqlNodeVar("K"), woqlNodeConst("about"), woqlNodeVar("C"))),
		woqlNot(woqlTriple(woqlNodeVar("PC"), woqlNodeConst("parent"), woqlNodeVar("C"))),
	)
}

// knowledgeWithoutConceptsQuery: a Knowledge with no about edge at all.
func knowledgeWithoutConceptsQuery() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("K"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Knowledge")),
		woqlTriple(woqlNodeVar("K"), woqlNodeConst("statement"), woqlValueVar("Statement")),
		woqlNot(woqlTriple(woqlNodeVar("K"), woqlNodeConst("about"), woqlNodeVar("X"))),
	)
}

// activityWithoutMentionsQuery: an Activity with no mentions edge at all.
func activityWithoutMentionsQuery() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Activity")),
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("summary"), woqlValueVar("Summary")),
		woqlNot(woqlTriple(woqlNodeVar("A"), woqlNodeConst("mentions"), woqlNodeVar("X"))),
	)
}

// activityWithoutOutcomeQuery: an Activity with no outcome value at all
// (Task 18f, v2 4th per-finding-kind query — same shape and bindings
// convention as the mentions query: Not(Triple A outcome _) over the data
// property, bindings A + Summary).
func activityWithoutOutcomeQuery() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Activity")),
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("summary"), woqlValueVar("Summary")),
		woqlNot(woqlTriple(woqlNodeVar("A"), woqlNodeConst("outcome"), woqlValueVar("X"))),
	)
}

// staleProjectQuery: a Project with at least one session that has a
// started_at, and NO session of the project with started_at >= Cutoff —
// i.e. the latest session start (a typed xsd:dateTime) is strictly before
// the cutoff. The comparison is the WOQL Gte over xsd:dateTime values
// (never lexical strings). The nested negation expresses "exists a started
// session AND none is recent" without multiplying solutions per session:
// stale(P) = ¬(¬∃S:session-of(P)∧has-start(S) ∨ ∃S':session-of(P)∧start(S')≥cutoff).
func staleProjectQuery() map[string]any {
	sessionOf := func(s, p string) map[string]any {
		return woqlTriple(woqlNodeVar(s), woqlNodeConst("project"), woqlNodeVar(p))
	}
	hasStart := func(s, at string) map[string]any {
		return woqlTriple(woqlNodeVar(s), woqlNodeConst("started_at"), woqlValueVar(at))
	}
	return woqlAnd(
		woqlTriple(woqlNodeVar("P"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Project")),
		woqlTriple(woqlNodeVar("P"), woqlNodeConst("name"), woqlValueVar("Name")),
		woqlNot(woqlOr(
			woqlNot(woqlAnd(sessionOf("S", "P"), hasStart("S", "SA"))),
			woqlAnd(sessionOf("S2", "P"), hasStart("S2", "SA2"),
				woqlGte(woqlDataVar("SA2"), woqlDataVar(ReviewQueryCutoff))),
		)),
	)
}

// ReviewQueryAST is the parametric reference bundle: finding kind → WOQL
// query AST. This is the single source of the review decision rules: the
// production path executes it, the AglogQuery document stores its
// serialized form for other implementations, and the repo (this constant)
// remains the truth both sides are checked against.
func ReviewQueryAST() map[string]any {
	return map[string]any{
		KindOrphanConcept:            orphanConceptQuery(),
		KindKnowledgeWithoutConcepts: knowledgeWithoutConceptsQuery(),
		KindActivityWithoutMentions:  activityWithoutMentionsQuery(),
		KindActivityWithoutOutcome:   activityWithoutOutcomeQuery(),
		KindStaleProject:             staleProjectQuery(),
	}
}

// ReviewQueryJSON serializes ReviewQueryAST for the AglogQuery.ast property
// (deterministic: encoding/json sorts map keys).
func ReviewQueryJSON() string {
	b, err := json.Marshal(ReviewQueryAST())
	if err != nil {
		panic(err) // map[string]any of strings and maps — cannot fail
	}
	return string(b)
}

// reviewQueryFor returns the executable form of one reference query with the
// cutoff bound as a TYPED xsd:dateTime value. Only the stale_project query
// is parametric: an Equals conjunct unifies the Cutoff variable with the
// typed constant (verified against live TerminusDB 12.1.0-rc3).
func reviewQueryFor(kind string, cutoff time.Time) map[string]any {
	q, _ := ReviewQueryAST()[kind].(map[string]any)
	if kind != KindStaleProject {
		return q
	}
	return woqlAnd(
		woqlEquals(woqlDataVar(ReviewQueryCutoff),
			woqlDataValue("xsd:dateTime", cutoff.Format(time.RFC3339))),
		q,
	)
}

// FindingsViaWoql is the production findings-as-data producer: it executes
// the reference queries against the live database. Rows are ordered by kind
// (orphan, knowledge, activity mentions, activity outcome, stale) and,
// within a kind, by subject — deterministic regardless of WOQL's solution
// order.
func FindingsViaWoql(c *Client, now time.Time, days int, ref string) ([]FindingData, error) {
	cutoff := now.AddDate(0, 0, -days)
	specs := []struct {
		kind       string
		subjectVar string
		labelVar   string
	}{
		{KindOrphanConcept, "C", "Label"},
		{KindKnowledgeWithoutConcepts, "K", "Statement"},
		{KindActivityWithoutMentions, "A", "Summary"},
		{KindActivityWithoutOutcome, "A", "Summary"},
		{KindStaleProject, "P", "Name"},
	}
	var rows []FindingData
	for _, s := range specs {
		query := reviewQueryFor(s.kind, cutoff)
		var bindings []map[string]any
		var err error
		if ref == "" {
			bindings, err = c.Woql(query)
		} else {
			bindings, err = c.WoqlAt(query, "local/commit/"+ref)
		}
		if err != nil {
			return nil, fmt.Errorf("reference query %s: %w", s.kind, err)
		}
		kindRows := make([]FindingData, 0, len(bindings))
		for _, b := range bindings {
			kindRows = append(kindRows, FindingData{
				Kind:    s.kind,
				Subject: woqlNodeString(b[s.subjectVar]),
				Label:   woqlLiteralString(b[s.labelVar]),
			})
		}
		sort.Slice(kindRows, func(i, j int) bool { return kindRows[i].Subject < kindRows[j].Subject })
		rows = append(rows, kindRows...)
	}
	return rows, nil
}

// FindingsFromDocs is the in-memory findings-as-data producer: the same
// decision rules as the reference WOQL queries, evaluated over typed slices
// with NO server and NO network (spec §3.3 fixed-clock determinism). The
// fixture path and the pure tests run on it; the reference-query test pins
// its equivalence with the WOQL producer.
func FindingsFromDocs(projects []Project, sessions []Session, activities []Activity,
	knowledge []Knowledge, concepts []Concept, now time.Time, days int) []FindingData {
	var data []FindingData
	usage := map[string]int{}
	for _, a := range activities {
		for _, id := range a.Mentions() {
			usage[id]++
		}
	}
	for _, k := range knowledge {
		for _, id := range k.About() {
			usage[id]++
		}
	}
	// Children (migration 009): a concept another concept is parented
	// under is curated structure, not an orphan — matching the reference
	// query's third negation.
	hasChildren := map[string]bool{}
	for _, cpt := range concepts {
		if cpt.ParentID() != "" {
			hasChildren[cpt.ParentID()] = true
		}
	}
	for _, c := range concepts {
		if usage[c.ID()] == 0 && !hasChildren[c.ID()] {
			data = append(data, FindingData{Kind: KindOrphanConcept, Subject: c.ID(), Label: c.Label()})
		}
	}
	for _, k := range knowledge {
		if len(k.About()) == 0 {
			data = append(data, FindingData{Kind: KindKnowledgeWithoutConcepts, Subject: k.ID(), Label: k.Statement()})
		}
	}
	for _, a := range activities {
		if len(a.Mentions()) == 0 {
			data = append(data, FindingData{Kind: KindActivityWithoutMentions, Subject: a.ID(), Label: a.Summary()})
		}
	}
	for _, a := range activities {
		if a.Outcome() == "" {
			data = append(data, FindingData{Kind: KindActivityWithoutOutcome, Subject: a.ID(), Label: a.Summary()})
		}
	}
	cutoff := now.AddDate(0, 0, -days)
	for _, p := range projects {
		last := ""
		for _, s := range sessions {
			if s.ProjectID() == p.ID() {
				if t := s.StartedAt(); t > last { // RFC3339 sorts lexicographically
					last = t
				}
			}
		}
		if last == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, last)
		if err == nil && ts.Before(cutoff) {
			data = append(data, FindingData{Kind: KindStaleProject, Subject: p.ID(), Label: p.Name()})
		}
	}
	return data
}

// RenderReviewFindings is the pure renderer: findings-as-data rows plus the
// raw document slices (the presentation-only Counts/ConceptUsage aggregates
// — cheap Go-side sums, deliberately not forced into WOQL) become the wire
// ReviewFindings. Hints, the 60-rune label truncation, suggestion prefill
// and severity all live HERE and only here; the renderer never re-decides
// a finding. Row order is preserved (the in-memory producer keeps the
// fixture byte-identical; the WOQL producer already sorts within a kind).
func RenderReviewFindings(data []FindingData, projects []Project, sessions []Session,
	activities []Activity, knowledge []Knowledge, concepts []Concept, now time.Time, days int) ReviewFindings {
	rf := ReviewFindings{
		GeneratedAt: now.Format(time.RFC3339),
		WindowDays:  days,
		Counts: map[string]int{
			"projects": len(projects), "sessions": len(sessions),
			"activities": len(activities), "knowledge": len(knowledge),
			"concepts": len(concepts),
		},
		ConceptUsage: map[string]int{},
		Findings:     []Finding{},
	}
	bump := func(ids []string) {
		for _, id := range ids {
			rf.ConceptUsage[id]++
		}
	}
	for _, a := range activities {
		bump(a.Mentions())
	}
	for _, k := range knowledge {
		bump(k.About())
	}
	for _, d := range data {
		switch d.Kind {
		case KindOrphanConcept:
			rf.Findings = append(rf.Findings, Finding{
				Kind: d.Kind, Subject: d.Subject, Label: d.Label,
				Hint:               "Never mentioned by any activity or knowledge",
				SuggestedPredicate: sptr("mentions"), SuggestedObject: sptr(d.Subject),
				Severity: "info",
			})
		case KindKnowledgeWithoutConcepts:
			rf.Findings = append(rf.Findings, Finding{
				Kind: d.Kind, Subject: d.Subject, Label: truncate(d.Label, 60),
				Hint:               "Link to one or more concepts",
				SuggestedPredicate: sptr("about"),
				Severity:           "info",
			})
		case KindActivityWithoutMentions:
			rf.Findings = append(rf.Findings, Finding{
				Kind: d.Kind, Subject: d.Subject, Label: truncate(d.Label, 60),
				Hint:               "Backfill mentions",
				SuggestedPredicate: sptr("mentions"),
				Severity:           "info",
			})
		case KindActivityWithoutOutcome:
			rf.Findings = append(rf.Findings, Finding{
				Kind: d.Kind, Subject: d.Subject, Label: truncate(d.Label, 60),
				Hint:     "Add --outcome ok|failed|blocked to the log entry",
				Severity: "info",
			})
		case KindStaleProject:
			rf.Findings = append(rf.Findings, Finding{
				Kind: d.Kind, Subject: d.Subject, Label: d.Label,
				Hint:     fmt.Sprintf("No session in the last %d days", days),
				Severity: "info",
			})
		}
	}
	return rf
}

// ReviewFromDocs is the pure composition (in-memory producer + renderer) —
// deterministic, no server. The fixture writer and the CLI markdown report
// run on it.
func ReviewFromDocs(projects []Project, sessions []Session, activities []Activity,
	knowledge []Knowledge, concepts []Concept, now time.Time, days int) ReviewFindings {
	data := FindingsFromDocs(projects, sessions, activities, knowledge, concepts, now, days)
	return RenderReviewFindings(data, projects, sessions, activities, knowledge, concepts, now, days)
}

// BuildReviewFindings is the production composition: pin the reference query
// document, execute the reference WOQL queries against the live database
// (cutoff bound as a typed xsd:dateTime), fetch the raw slices for the
// renderer's presentation aggregates, and render. The Desktop API /review
// serves this. A ref-pinned read (M2.12) skips the AglogQuery ensure — a
// historical read must not write; the decision rules are the inline WOQL
// queries, the pinned document is provenance — and computes findings at
// that commit; the staleness cutoff stays wall-clock (it is an analysis
// parameter, not data).
func BuildReviewFindings(c *Client, now time.Time, days int, ref string) (ReviewFindings, error) {
	if ref == "" {
		if err := EnsureAglogQuery(c, ReviewQueryName, ReviewQueryVersion, ReviewQueryJSON()); err != nil {
			return ReviewFindings{}, err
		}
	}
	data, err := FindingsViaWoql(c, now, days, ref)
	if err != nil {
		return ReviewFindings{}, err
	}
	projects, sessions, activities, knowledge, concepts, err := FetchReviewDocsAt(c, ref)
	if err != nil {
		return ReviewFindings{}, err
	}
	return RenderReviewFindings(data, projects, sessions, activities, knowledge, concepts, now, days), nil
}
