package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP stdio server (plan Task 19b): typed tools over the domain core.
// The layering rule applies — this file is a TRANSPORT layer: JSON in,
// validation that mirrors the CLI's reconciled rules, calls to the same
// domain functions the CLI uses (contextDocs, Ensure*, ReadState,
// WriteState, c.Post/c.Replace), JSON out. No business logic lives here;
// every rule enforced below cites its CLI twin.

// Named string types carry the vocabularies as real JSON-Schema enums.
// jsonschema-go infers a named string as plain "string" (infer.go), so each
// enum type is registered with an explicit schema at construction — the
// SDK validates tool inputs against it, rejecting invalid values as tool
// errors before the handler runs (server.go toolForErr → applySchema).
type (
	mcpLogKind       string // activityKinds (log.go)
	mcpOutcome       string // activityOutcomes (log.go)
	mcpActorType     string // actorTypes (migrate.go)
	mcpSessionAction string // start|end (session.go CmdSession)
	mcpPredicate     string // predicateCardinality keys (link.go)
)

// --- aglog_query -----------------------------------------------------------

type mcpQueryIn struct {
	Query string `json:"query" jsonschema:"search terms (hybrid vector + term search)"`
	Count int    `json:"count,omitempty" jsonschema:"max hits per kind (default 10)"`
}

// mcpHit is one structured search hit, mirroring what the context path
// returns: a Knowledge or Activity document with its id, text, timestamp
// and (knowledge only) the labels of its about concepts.
type mcpHit struct {
	ID        string   `json:"id"`
	Type      string   `json:"type"`                // "Knowledge" | "Activity"
	Kind      string   `json:"kind,omitempty"`      // Activity kind
	Statement string   `json:"statement,omitempty"` // Knowledge statement
	Summary   string   `json:"summary,omitempty"`   // Activity summary
	At        string   `json:"at"`
	About     []string `json:"about,omitempty"` // concept labels (Knowledge)
}

type mcpQueryOut struct {
	Hits []mcpHit `json:"hits"`
}

// mcpQueryTool answers a query via the context seam (context.go
// contextDocs): hybrid /api/search with the term fallback, then the
// ContextReport ranking — term score first, search distance as the
// tiebreak on the search path, recency last, with the search-membership
// floor so a semantic-only hit is never silently dropped. The comparator
// and the per-kind cap duplicate ContextReport's (context.go) because
// that function renders text; the semantics are pinned by the shared
// tests.
func mcpQueryTool(_ context.Context, _ *mcp.CallToolRequest, in mcpQueryIn) (*mcp.CallToolResult, mcpQueryOut, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, mcpQueryOut{}, errors.New(`query must not be empty (usage: aglog_query {"query": "search terms"})`)
	}
	limit := in.Count
	if limit <= 0 {
		limit = 10 // ContextReport's default (context.go)
	}
	c := NewClient(LoadConfig())
	knowledge, activities, concepts, searchDist, err := contextDocs(c, in.Query, limit)
	if err != nil {
		return nil, mcpQueryOut{}, err
	}
	labels := map[string]string{}
	for _, con := range concepts {
		labels[con.ID()] = con.Label()
	}
	aboutLabels := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			if l := labels[id]; l != "" {
				out = append(out, l)
			}
		}
		return out
	}
	terms := strings.Fields(strings.ToLower(in.Query))

	type ranked struct {
		hit   mcpHit
		score int
		dist  float64
		key   string
	}
	rank := func(in []ranked) { // ContextReport's comparator, verbatim semantics
		sort.Slice(in, func(i, j int) bool {
			if in[i].score != in[j].score {
				return in[i].score > in[j].score
			}
			if searchDist != nil && in[i].dist != in[j].dist {
				return in[i].dist < in[j].dist
			}
			return in[i].key > in[j].key
		})
	}
	cap := func(in []ranked) []mcpHit {
		var out []mcpHit
		for i, e := range in {
			if i >= limit {
				break
			}
			out = append(out, e.hit)
		}
		return out
	}

	var ks, as []ranked
	for _, k := range knowledge {
		lbl := strings.Join(aboutLabels(k.About()), ", ")
		score := ScoreText(k.Statement()+" "+k.Detail(), terms) + ScoreText(lbl, terms)
		dist, hit := searchDist[k.ID()]
		if score == 0 && !hit {
			continue // term path drops score-0 (context.go)
		}
		ks = append(ks, ranked{mcpHit{
			ID: k.ID(), Type: "Knowledge", Statement: k.Statement(), At: k.At(),
			About: aboutLabels(k.About()),
		}, score, dist, k.At()})
	}
	for _, a := range activities {
		score := ScoreText(a.Summary()+" "+a.Detail(), terms)
		dist, hit := searchDist[a.ID()]
		if score == 0 && !hit {
			continue // term path drops score-0 (context.go)
		}
		as = append(as, ranked{mcpHit{
			ID: a.ID(), Type: "Activity", Kind: a.Kind(), Summary: a.Summary(), At: a.At(),
		}, score, dist, a.At()})
	}
	rank(ks)
	rank(as)

	// Knowledge first, then Activities — the report's section order
	// (context.go); always a non-nil array so the structured output is
	// `[]`, never `null` (the SDK validates output schemas).
	hits := append([]mcpHit{}, cap(ks)...)
	hits = append(hits, cap(as)...)
	return nil, mcpQueryOut{Hits: hits}, nil
}

// --- aglog_log -------------------------------------------------------------

type mcpLogIn struct {
	Kind      mcpLogKind `json:"kind" jsonschema:"decide|document|fix|implement|investigate|verify"`
	Summary   string     `json:"summary" jsonschema:"one-line summary"`
	At        string     `json:"at,omitempty" jsonschema:"optional explicit RFC3339 timestamp, normalized to UTC whole seconds; shared by the Activity and every artifact this call creates"`
	Detail    string     `json:"detail,omitempty" jsonschema:"detail payload (inline text)"`
	Mentions  []string   `json:"mentions,omitempty" jsonschema:"concept labels to mention"`
	Artifacts []string   `json:"artifacts,omitempty" jsonschema:"produced artifact locators (path/ARN/URI) — the generic Artifact identity; use aglog_artifact to attach kind/label/properties"`
	// Locator mirrors the CLI's --locator: locators to mark as produced
	// (same Artifact identity/upsert semantics as artifacts). It exists
	// so MCP callers can use the CLI's spelling for the same operation.
	Locator    []string   `json:"locator,omitempty" jsonschema:"produced artifact locators (path/ARN/URI), same semantics as CLI --locator"`
	References []string   `json:"references,omitempty" jsonschema:"Artifact ids this activity is about (Activity.references; validated to exist)"`
	Outcome    mcpOutcome `json:"outcome,omitempty" jsonschema:"ok|failed|blocked — structured result of this activity"`
	Commit     string     `json:"commit,omitempty" jsonschema:"commit hash — pins the repo state as one artifact"`
	Repo       string     `json:"repo,omitempty" jsonschema:"repository slug — attaches Artifact.repository to every artifact of this entry"`
	// Actors (Task 18g): activity-level attribution, mirroring the CLI's
	// repeatable --actor flag — each entry is "name" (pre-existing actor)
	// or "name:type" (may create a new actor with explicit provenance).
	// Absent resolves to [session.actor] at write time.
	Actors []string `json:"actors,omitempty" jsonschema:"actor attribution entries: name or name:type (type: agent|human|automation)"`
}

type mcpLogOut struct {
	ID         string   `json:"id"`
	References []string `json:"references,omitempty"`
	Produced   []string `json:"produced,omitempty"`
}

// normalizeMCPLocators applies the CLI splitCSV semantics to MCP array
// entries: trim surrounding whitespace and drop empty entries. The MCP
// schema has no length constraint, so a blank locator must be removed
// BEFORE validation and writes — otherwise it would be counted by the
// repo/commit guards yet skipped by the write loop, or (worse) mint an
// Artifact with an empty locator from artifacts:[”].
func normalizeMCPLocators(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// mcpLogTool records one Activity in the active session — CmdLog (log.go)
// without the flag/stdin plumbing: same vocabularies, same reconciled
// rules (repo requires artifacts/locator-or-commit; commit is exclusive
// with artifacts/locator), same state-file binding, same document shape.
// `at` is parsed with the CLI's strict parseAt before any write, then the
// shared write batch stamps the Activity and every artifact it creates with
// the same normalized value.
func mcpLogTool(_ context.Context, _ *mcp.CallToolRequest, in mcpLogIn) (*mcp.CallToolResult, mcpLogOut, error) {
	kind := string(in.Kind)
	if !slices.Contains(activityKinds, kind) {
		return nil, mcpLogOut{}, fmt.Errorf("unknown kind %q (allowed: %s)", kind, strings.Join(activityKinds, ", "))
	}
	if in.Summary == "" {
		return nil, mcpLogOut{}, errors.New("log requires kind and summary")
	}
	outcome := string(in.Outcome)
	if outcome != "" && !slices.Contains(activityOutcomes, outcome) {
		return nil, mcpLogOut{}, fmt.Errorf("unknown outcome %q (allowed: %s)", outcome, strings.Join(activityOutcomes, ", "))
	}
	// Explicit at is validated/normalized BEFORE any state/DB write, matching
	// CmdLog's --at ordering: an invalid value cannot leave an Activity,
	// Artifact, Concept, or state-file advance behind.
	explicitAt, err := parseAt(in.At)
	if err != nil {
		return nil, mcpLogOut{}, err
	}

	// Normalize BEFORE the reconciled guards: len(in.Artifacts) is not a
	// valid proxy for "will write an artifact" when entries may be blank.
	artifactLocators := normalizeMCPLocators(in.Artifacts)
	locatorValues := normalizeMCPLocators(in.Locator)
	// The CLI's reconciled rules (log.go, Tasks 18e/18f), checked before
	// any write so no partial state is recorded.
	if in.Repo != "" && len(artifactLocators) == 0 && len(locatorValues) == 0 && in.Commit == "" {
		return nil, mcpLogOut{}, errors.New("repo requires artifacts, locator or commit (the repository edge attaches to the entry's artifacts)")
	}
	if in.Commit != "" && (len(artifactLocators) > 0 || len(locatorValues) > 0) {
		return nil, mcpLogOut{}, errors.New("commit cannot be combined with artifacts or locator (log file paths with artifacts, a repo state with commit)")
	}

	st, found, err := ReadState()
	if err != nil {
		return nil, mcpLogOut{}, err
	}
	if !found {
		return nil, mcpLogOut{}, errors.New("no active session in this directory (aglog session start first)")
	}
	if st.Ended {
		return nil, mcpLogOut{}, errEndedSession(st.SessionID)
	}
	sid := st.SessionID
	actor := st.Actor
	if actor == "" {
		actor = "aglog"
	}

	c := NewClient(LoadConfig())
	// references (migration 007): validate existence + Artifact type
	// BEFORE any collect-write — the CLI --references rule, so a bad
	// reference records nothing at all.
	referenceIDs, err := validateArtifactReferences(c, in.References)
	if err != nil {
		return nil, mcpLogOut{}, err
	}
	// ONE commit per logical event (Task 18h): the CLI's batched write
	// path, mirrored here — the MCP tools inherit the same cadence.
	b := newWriteBatchAt(c, explicitAt)
	// Activity-level attribution (Task 18g) — the CLI's --actor semantics
	// via the shared resolver: absent resolves to [session.actor] at write
	// time; name entries resolve only pre-existing actors; name:type may
	// create with explicit provenance. Resolved BEFORE any collect-write
	// so a bad spec records nothing at all.
	actorIDs, err := resolveActivityActors(c, in.Actors, sid, b)
	if err != nil {
		return nil, mcpLogOut{}, err
	}
	mentionIDs, err := b.addConcepts(in.Mentions)
	if err != nil {
		return nil, mcpLogOut{}, err
	}
	var repoID string
	if in.Repo != "" {
		if repoID, err = b.addRepository(in.Repo, "", ""); err != nil {
			return nil, mcpLogOut{}, err
		}
	}
	var artifactIDs []string
	if in.Commit != "" {
		id, err := b.addArtifact(in.Commit, "", in.Commit, repoID, actor)
		if err != nil {
			return nil, mcpLogOut{}, err
		}
		artifactIDs = append(artifactIDs, id)
	}
	for _, p := range artifactLocators {
		id, err := b.addArtifact(p, "", "", repoID, actor)
		if err != nil {
			return nil, mcpLogOut{}, err
		}
		artifactIDs = append(artifactIDs, id)
	}
	// locator (migration 007) mirrors the CLI's --locator: the same
	// locator-keyed upsert, marking the external object as produced.
	for _, locator := range locatorValues {
		id, err := b.addArtifact(locator, "", "", repoID, actor)
		if err != nil {
			return nil, mcpLogOut{}, err
		}
		artifactIDs = append(artifactIDs, id)
	}
	// "produced" is emitted as [] (never null) even when unset — the CLI's
	// explicit-empty-array rule (log.go); mentions is already non-nil.
	if artifactIDs == nil {
		artifactIDs = []string{}
	}

	doc := map[string]any{
		"@type":    "Activity",
		"kind":     kind,
		"summary":  in.Summary,
		"at":       b.timestamp(),
		"session":  sid,
		"mentions": mentionIDs,
		"produced": artifactIDs,
	}
	if in.Detail != "" {
		doc["detail"] = in.Detail
	}
	if outcome != "" {
		doc["outcome"] = outcome
	}
	if len(referenceIDs) > 0 {
		// references (migration 007): the external-object artifacts this
		// activity is about — distinct from `produced`.
		doc["references"] = referenceIDs
	}
	// actors was resolved before any collect-write (see above).
	doc["actors"] = actorIDs
	// ONE commit for the whole event (Task 18h) — the batch's array POST
	// carries the Activity plus everything it references.
	id, err := b.flush(doc, actor, fmt.Sprintf("%s: %s", kind, in.Summary))
	if err != nil {
		return nil, mcpLogOut{}, err
	}
	st.LastActivityID = id
	if err := WriteState(st); err != nil {
		return nil, mcpLogOut{}, err
	}
	return nil, mcpLogOut{ID: id, References: referenceIDs, Produced: artifactIDs}, nil
}

// --- aglog_know ------------------------------------------------------------

type mcpKnowIn struct {
	Statement  string   `json:"statement" jsonschema:"durable lesson statement"`
	At         string   `json:"at,omitempty" jsonschema:"optional explicit RFC3339 timestamp, normalized to UTC whole seconds, for the Knowledge"`
	About      []string `json:"about,omitempty" jsonschema:"concept labels the statement is about"`
	Detail     string   `json:"detail,omitempty" jsonschema:"detail payload (inline text)"`
	References []string `json:"references,omitempty" jsonschema:"Artifact ids this knowledge is about (Knowledge.references; validated to exist)"`
}

type mcpKnowOut struct {
	ID         string   `json:"id"`
	References []string `json:"references,omitempty"`
}

// mcpKnowTool records a durable lesson — CmdKnow (know.go) without the
// flag/stdin plumbing: discovered_in defaults to the active session's
// last activity, exactly as the CLI attributes it.
func mcpKnowTool(_ context.Context, _ *mcp.CallToolRequest, in mcpKnowIn) (*mcp.CallToolResult, mcpKnowOut, error) {
	statement := strings.TrimSpace(in.Statement)
	if statement == "" {
		return nil, mcpKnowOut{}, errors.New("know requires a statement")
	}
	// Validate/normalize before any state or DB write: an invalid at cannot
	// leave the Knowledge or its about-concepts behind (CmdKnow's rule).
	explicitAt, err := parseAt(in.At)
	if err != nil {
		return nil, mcpKnowOut{}, err
	}
	st, found, err := ReadState()
	if err != nil {
		return nil, mcpKnowOut{}, err
	}
	if found && st.Ended {
		return nil, mcpKnowOut{}, errEndedSession(st.SessionID)
	}
	actor := st.Actor
	if actor == "" {
		actor = "aglog"
	}

	c := NewClient(LoadConfig())
	// references (migration 007): validate existence + Artifact type
	// BEFORE any collect-write — the CLI --references rule.
	referenceIDs, err := validateArtifactReferences(c, in.References)
	if err != nil {
		return nil, mcpKnowOut{}, err
	}
	// ONE commit per logical event (Task 18h) — the CLI's batched write
	// path, mirrored here.
	b := newWriteBatchAt(c, explicitAt)
	aboutIDs, err := b.addConcepts(in.About)
	if err != nil {
		return nil, mcpKnowOut{}, err
	}
	doc := map[string]any{
		"@type":     "Knowledge",
		"statement": statement,
		"at":        b.timestamp(),
		"about":     aboutIDs, // required Set
	}
	if in.Detail != "" {
		doc["detail"] = in.Detail
	}
	if len(referenceIDs) > 0 {
		// references (migration 007): the external-object artifacts this
		// knowledge is about — distinct from `about` (Concepts).
		doc["references"] = referenceIDs
	}
	if found {
		if disc := st.LastActivityID; disc != "" {
			doc["discovered_in"] = disc
		}
	}
	id, err := b.flush(doc, actor, "know: "+truncate(statement, 80))
	if err != nil {
		return nil, mcpKnowOut{}, err
	}
	return nil, mcpKnowOut{ID: id, References: referenceIDs}, nil
}

// --- aglog_artifact ---------------------------------------------------------

type mcpArtifactIn struct {
	Kind    string `json:"kind" jsonschema:"namespaced kind, e.g. aws:ec2:instance (required)"`
	Locator string `json:"locator" jsonschema:"stable external-object locator: path, ARN or URI (required)"`
	At      string `json:"at,omitempty" jsonschema:"optional explicit RFC3339 timestamp; normalized to UTC whole seconds; asserted on create and upsert, preserved when omitted"`
	Label   string `json:"label,omitempty" jsonschema:"human display label"`
	// Properties is raw JSON, not map[string]any: sys:JSON accepts any
	// JSON value (object, array, scalar, null), and decoding into
	// map[string]any would both reject non-objects and round numbers to
	// float64. The handler decodes it with UseNumber. RawMessage is nil
	// when the field is absent and holds the literal "null" for an
	// explicit null, so the two stay distinguishable.
	Properties json.RawMessage `json:"properties,omitempty" jsonschema:"arbitrary JSON value stored as sys:JSON properties"`
}

type mcpArtifactOut struct {
	ID         string `json:"id"`
	Locator    string `json:"locator"`
	Kind       string `json:"kind"`
	Label      string `json:"label,omitempty"`
	Properties any    `json:"properties"`
}

// mcpArtifactTool is the MCP twin of `aglog artifact add`: the same shared
// upsert core (artifactUpsert), with an optional explicit at and no
// project/session. It writes exactly one Artifact by locator; project
// visibility is link-derived — attach the artifact with aglog_log
// references/locator or aglog_link.
func mcpArtifactTool(_ context.Context, _ *mcp.CallToolRequest, in mcpArtifactIn) (*mcp.CallToolResult, mcpArtifactOut, error) {
	if strings.TrimSpace(in.Kind) == "" || strings.TrimSpace(in.Locator) == "" {
		return nil, mcpArtifactOut{}, errors.New("artifact requires kind and locator")
	}
	// Same strict validation and normalization as `artifact add --at`, done
	// before properties parsing and before any write.
	explicitAt, err := parseAt(in.At)
	if err != nil {
		return nil, mcpArtifactOut{}, err
	}

	// properties is arbitrary JSON (sys:JSON), so decode the raw input
	// with UseNumber: map[string]any would reject arrays/scalars/null and
	// float64 would round integers > 2^53.
	hasProps := in.Properties != nil
	var props any
	if hasProps {
		if err := readJSON(in.Properties, &props); err != nil {
			return nil, mcpArtifactOut{}, fmt.Errorf("invalid properties JSON: %w", err)
		}
	}
	c := NewClient(LoadConfig())
	id, err := artifactUpsert(c, artifactUpsertInput{
		Locator: in.Locator, Kind: in.Kind, Label: in.Label,
		Properties: props, HasProperties: hasProps, At: explicitAt,
	}, "aglog")
	if err != nil {
		return nil, mcpArtifactOut{}, err
	}
	// Echo the stored envelope so the caller sees the round-tripped
	// kind/label/properties (including values preserved across an
	// upsert that omitted them). A successful write followed by an
	// unreadable/missing document is a TOOL error, not a success with
	// empty required fields.
	doc, found, err := c.GetOne(id)
	if err != nil {
		return nil, mcpArtifactOut{}, fmt.Errorf("artifact %s written but read-back failed: %w", id, err)
	}
	if !found {
		return nil, mcpArtifactOut{}, fmt.Errorf("artifact %s written but missing on read-back", id)
	}
	art := parseArtifact(doc)
	out := mcpArtifactOut{ID: id, Locator: art.Locator(), Kind: art.Kind(), Label: art.Label()}
	if art.HasProperties() {
		stored := art.Properties()
		if stored == nil {
			// omitempty on an interface would drop an explicit JSON null;
			// RawMessage keeps the key present with a null value.
			out.Properties = json.RawMessage("null")
		} else {
			out.Properties = stored
		}
	}
	return nil, out, nil
}

// --- aglog_usage -----------------------------------------------------------

// mcpUsageIn mirrors the UsageAddInput surface (usage.go) one-for-one:
// provider/model are required; the rest is optional. Telemetry is the
// inline twin of the CLI's --telemetry file/stdin flag: raw JSON decoded
// with UseNumber so sys:JSON numbers keep their exact lexemes.
type mcpUsageIn struct {
	Provider         string          `json:"provider" jsonschema:"provider name (required)"`
	Model            string          `json:"model" jsonschema:"model name (required)"`
	Session          string          `json:"session,omitempty" jsonschema:"session id (default: the activity's session, else the active .aglog-session.json)"`
	Activity         string          `json:"activity,omitempty" jsonschema:"activity id (must belong to the resolved session)"`
	ReasoningLevel   string          `json:"reasoning_level,omitempty" jsonschema:"provider-specific reasoning level (free string; trimmed)"`
	At               string          `json:"at,omitempty" jsonschema:"optional explicit RFC3339 timestamp, normalized to UTC whole seconds (default: now UTC)"`
	ProviderEndpoint string          `json:"provider_endpoint,omitempty" jsonschema:"provider endpoint URL (absolute http/https with non-empty host; no userinfo/query/fragment; stored exactly after trimming)"`
	ProviderKind     string          `json:"provider_kind,omitempty" jsonschema:"provider kind metadata"`
	Telemetry        json.RawMessage `json:"telemetry,omitempty" jsonschema:"arbitrary JSON value stored as sys:JSON telemetry"`
}

// mcpUsageTool is the MCP twin of `aglog usage add`: the same AddUsage
// domain call, so validation, resolution and stored documents agree with
// the CLI byte for byte. No business logic lives here.
func mcpUsageTool(_ context.Context, _ *mcp.CallToolRequest, in mcpUsageIn) (*mcp.CallToolResult, UsageAddResult, error) {
	// Telemetry is arbitrary JSON (sys:JSON): decode the raw input with
	// UseNumber — map[string]any would reject non-objects and float64
	// would round integers > 2^53. An explicit JSON null stays present
	// (HasTelemetry), exactly as the CLI's --telemetry with a null file.
	var telemetry any
	if in.Telemetry != nil {
		if err := readJSON(in.Telemetry, &telemetry); err != nil {
			return nil, UsageAddResult{}, fmt.Errorf("invalid telemetry JSON: %w", err)
		}
	}
	res, err := AddUsage(NewClient(LoadConfig()), UsageAddInput{
		Provider:         in.Provider,
		Model:            in.Model,
		Session:          in.Session,
		Activity:         in.Activity,
		ReasoningLevel:   in.ReasoningLevel,
		At:               in.At,
		ProviderEndpoint: in.ProviderEndpoint,
		ProviderKind:     in.ProviderKind,
		Telemetry:        telemetry,
		HasTelemetry:     in.Telemetry != nil,
	})
	if err != nil {
		return nil, UsageAddResult{}, err
	}
	// The structured output is the DOMAIN result (usage/model/provider/
	// session/activity) so CLI and MCP results stay comparable.
	return nil, res, nil
}

// --- aglog_actor_remint ----------------------------------------------------

// mcpRemintIn mirrors the domain RemintInput JSON tags exactly
// (remint.go): from/to/dry_run. dry_run is optional and defaults false.
type mcpRemintIn struct {
	From   string `json:"from" jsonschema:"legacy source actor id Actor/<slug> (required)"`
	To     string `json:"to" jsonschema:"owner-qualified target actor id Actor/<owner-slug>/<agent-slug> (required)"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"validate and report the rewrite plan without writing graph or state"`
}

// mcpActorRemintTool is the MCP twin of `aglog actor remint`: the same
// RemintActor domain call, so validation, rewrite and state repair agree
// with the CLI. The structured output is the DOMAIN RemintResult verbatim
// — the CLI-only state_file_would_change spelling stays CLI-only so CLI
// and MCP results remain comparable.
func mcpActorRemintTool(_ context.Context, _ *mcp.CallToolRequest, in mcpRemintIn) (*mcp.CallToolResult, RemintResult, error) {
	res, err := RemintActor(NewClient(LoadConfig()), RemintInput{
		From:   in.From,
		To:     in.To,
		DryRun: in.DryRun,
	})
	if err != nil {
		return nil, RemintResult{}, err
	}
	return nil, res, nil
}

// --- aglog_harness_rm -------------------------------------------------------

// mcpHarnessRmIn mirrors the domain HarnessRemoveResult input:
// id/dry_run. dry_run is optional and defaults false.
type mcpHarnessRmIn struct {
	ID     string `json:"id" jsonschema:"AgentHarness id to delete (AgentHarness/<slug>, required)"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"validate and report the removal without writing"`
}

// mcpHarnessRmTool is the MCP twin of `aglog harness rm`: the same
// RemoveAgentHarness domain call, so the orphan guard and the atomic
// delete are identical to the CLI.
func mcpHarnessRmTool(_ context.Context, _ *mcp.CallToolRequest, in mcpHarnessRmIn) (*mcp.CallToolResult, HarnessRemoveResult, error) {
	res, err := RemoveAgentHarness(NewClient(LoadConfig()), in.ID, in.DryRun)
	if err != nil {
		return nil, HarnessRemoveResult{}, err
	}
	return nil, res, nil
}

// --- aglog_link -------------------------------------------------------------

type mcpLinkIn struct {
	Subject   string       `json:"subject" jsonschema:"subject document id (e.g. Artifact/..., Knowledge/...)"`
	Predicate mcpPredicate `json:"predicate" jsonschema:"edge predicate from the CLI link whitelist (references, part_of, ...)"`
	Object    string       `json:"object" jsonschema:"object document id"`
}

type mcpLinkOut struct {
	Result    string `json:"result"`
	Subject   string `json:"subject"`
	Predicate string `json:"predicate"`
	Object    string `json:"object"`
}

// mcpLinkTool mirrors `aglog link`: ApplyLink is the single implementation
// (same whitelist, existence checks and atomic WOQL mutation), so agents
// can create the migration-007 edges Artifact.references,
// Artifact.part_of and Knowledge.references. Project visibility is
// link-derived: linking an in-scope Activity/Knowledge to an Artifact
// brings it — plus its references/part_of closure — into that project's
// graph.
func mcpLinkTool(_ context.Context, _ *mcp.CallToolRequest, in mcpLinkIn) (*mcp.CallToolResult, mcpLinkOut, error) {
	if strings.TrimSpace(in.Subject) == "" || strings.TrimSpace(in.Object) == "" {
		return nil, mcpLinkOut{}, errors.New("link requires subject, predicate and object")
	}
	pred := string(in.Predicate)
	if _, ok := predicateCardinality[pred]; !ok {
		return nil, mcpLinkOut{}, sentinelErrorf(ErrPredicateNotAllowed,
			"unknown predicate %q (allowed: %s)", pred, allowedPredicates())
	}
	result, err := ApplyLink(NewClient(LoadConfig()), in.Subject, pred, in.Object, "")
	if err != nil {
		return nil, mcpLinkOut{}, err
	}
	return nil, mcpLinkOut{Result: result, Subject: in.Subject, Predicate: pred, Object: in.Object}, nil
}

// --- aglog_session ---------------------------------------------------------

type mcpSessionIn struct {
	Action           mcpSessionAction `json:"action" jsonschema:"start|end"`
	Project          string           `json:"project,omitempty" jsonschema:"project name (required for start)"`
	Actor            string           `json:"actor,omitempty" jsonschema:"actor name (required for start)"`
	ActorType        mcpActorType     `json:"actor_type,omitempty" jsonschema:"agent|human|automation — the actor's type (default agent)"`
	Summary          string           `json:"summary,omitempty" jsonschema:"what this session will do"`
	Model            string           `json:"model,omitempty" jsonschema:"model name running this session (legacy Session string + Model upsert when provider is also given)"`
	Provider         string           `json:"provider,omitempty" jsonschema:"provider serving the model (legacy Session string + Provider upsert)"`
	Harness          string           `json:"harness,omitempty" jsonschema:"AgentHarness name for a non-human actor (sets/updates Actor.instance_of; derived from the actor slug when omitted for an agent/automation without one)"`
	ReasoningLevel   string           `json:"reasoning_level,omitempty" jsonschema:"provider-specific reasoning level for the session-level ModelUsage (requires model and provider)"`
	ProviderEndpoint string           `json:"provider_endpoint,omitempty" jsonschema:"provider endpoint URL (absolute http/https with non-empty host; no userinfo/query/fragment; requires provider)"`
	ProviderKind     string           `json:"provider_kind,omitempty" jsonschema:"provider kind metadata (requires provider)"`
	ParentSession    string           `json:"parent_session,omitempty" jsonschema:"id of the session that delegated this one (bare or Session/-prefixed)"`
	Repo             string           `json:"repo,omitempty" jsonschema:"repository slug — ensures a Repository node and links Session.repository"`
	RepoRemote       string           `json:"repo_remote,omitempty" jsonschema:"repository clone URL (sets/updates Repository.remote)"`
	RepoPath         string           `json:"repo_path,omitempty" jsonschema:"repository local path (sets/updates Repository.path)"`
}

type mcpSessionOut struct {
	ID string `json:"id"`
}

// mcpSessionTool starts or ends a session — the SessionStart/sessionEnd
// domain calls (session.go) without the flag plumbing, with the SAME
// state-file binding as the CLI: a harness spawns `aglog mcp` in its cwd,
// and `.aglog-session.json` there scopes the session for every subsequent
// tool call.
func mcpSessionTool(_ context.Context, _ *mcp.CallToolRequest, in mcpSessionIn) (*mcp.CallToolResult, mcpSessionOut, error) {
	switch in.Action {
	case "start":
		return mcpSessionStart(in)
	case "end":
		return mcpSessionEnd()
	default:
		return nil, mcpSessionOut{}, fmt.Errorf("unknown session action %q (allowed: start, end)", in.Action)
	}
}

// mcpSessionStart routes through SessionStart (session.go) — the same
// domain call the CLI uses — so validation, the migration-008 dual write
// (Provider/Model/AgentHarness upserts, Actor.instance_of, the
// session-level ModelUsage) and the stored documents agree byte for
// byte. The state-file binding is identical to the CLI's.
func mcpSessionStart(in mcpSessionIn) (*mcp.CallToolResult, mcpSessionOut, error) {
	res, err := SessionStart(NewClient(LoadConfig()), SessionStartInput{
		Actor:            in.Actor,
		ActorType:        string(in.ActorType),
		Project:          in.Project,
		Summary:          in.Summary,
		Repo:             in.Repo,
		RepoRemote:       in.RepoRemote,
		RepoPath:         in.RepoPath,
		Model:            in.Model,
		Provider:         in.Provider,
		ProviderEndpoint: in.ProviderEndpoint,
		ProviderKind:     in.ProviderKind,
		ReasoningLevel:   in.ReasoningLevel,
		Harness:          in.Harness,
		ParentSession:    in.ParentSession,
	})
	if err != nil {
		return nil, mcpSessionOut{}, err
	}
	if err := WriteState(State{SessionID: res.SessionID, Actor: in.Actor, Project: in.Project, ProjectID: res.ProjectID}); err != nil {
		return nil, mcpSessionOut{}, err
	}
	return nil, mcpSessionOut{ID: res.SessionID}, nil
}

func mcpSessionEnd() (*mcp.CallToolResult, mcpSessionOut, error) {
	st, found, err := ReadState()
	if err != nil {
		return nil, mcpSessionOut{}, err
	}
	if !found {
		return nil, mcpSessionOut{}, errors.New("no active session in this directory (aglog session start first)")
	}
	c := NewClient(LoadConfig())
	doc, ok, err := c.GetOne(st.SessionID)
	if err != nil {
		return nil, mcpSessionOut{}, err
	}
	if !ok {
		return nil, mcpSessionOut{}, fmt.Errorf("session %s not found in db", st.SessionID)
	}
	doc["ended_at"] = nowUTC()
	if err := c.Replace(doc, st.Actor, "session end"); err != nil {
		return nil, mcpSessionOut{}, err
	}
	// Keep the state file but mark the session ended so a later
	// log/know refuses with a pointed error (session.go).
	st.Ended = true
	if err := WriteState(st); err != nil {
		return nil, mcpSessionOut{}, err
	}
	return nil, mcpSessionOut{ID: st.SessionID}, nil
}

// --- server assembly -------------------------------------------------------

// mcpEnumSchema builds the JSON Schema for a string enum vocabulary.
func mcpEnumSchema(values []string) *jsonschema.Schema {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return &jsonschema.Schema{Type: "string", Enum: enum}
}

// mcpInputSchema infers the input schema for a tool's In type, overriding
// the named enum types with explicit enum schemas (plain inference maps a
// named string to bare "string"). Static: fixed types, so a construction
// failure is a programming error and panics at init.
func mcpInputSchema[T any](overrides map[reflect.Type]*jsonschema.Schema) *jsonschema.Schema {
	s, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: overrides})
	if err != nil {
		panic(err)
	}
	return s
}

var (
	mcpLogInSchema = mcpInputSchema[mcpLogIn](map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[mcpLogKind](): mcpEnumSchema(activityKinds),
		reflect.TypeFor[mcpOutcome](): mcpEnumSchema(activityOutcomes),
	})
	mcpKnowInSchema = mcpInputSchema[mcpKnowIn](nil)
	// json.RawMessage is a byte slice to the schema inferencer; override
	// it to the unrestricted schema so the nested properties value may be
	// ANY JSON (object, array, scalar, null) while the tool's top-level
	// schema stays additionalProperties:false.
	mcpArtifactInSchema = mcpInputSchema[mcpArtifactIn](map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): {},
	})
	mcpLinkInSchema = mcpInputSchema[mcpLinkIn](map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[mcpPredicate](): mcpEnumSchema(predicateList()),
	})
	// Telemetry is raw JSON like aglog_artifact.properties: override the
	// byte-slice inference so the nested value may be ANY JSON (object,
	// array, scalar, null) while the tool schema stays
	// additionalProperties:false.
	mcpUsageInSchema = mcpInputSchema[mcpUsageIn](map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): {},
	})
	mcpRemintInSchema  = mcpInputSchema[mcpRemintIn](nil)
	mcpSessionInSchema = mcpInputSchema[mcpSessionIn](map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[mcpSessionAction](): mcpEnumSchema([]string{"start", "end"}),
		reflect.TypeFor[mcpActorType]():     mcpEnumSchema(actorTypes),
	})
)

// NewMCPServer builds the aglog MCP server: nine typed tools over the
// domain core. JSON schemas are generated from the input structs (the
// SDK's AddTool inference); the vocabularies surface as real enums.
// Migration-007 semantics are first-class: aglog_artifact upserts the
// generic external-object envelope, aglog_log/aglog_know carry
// references, and aglog_link curates references/part_of so project
// visibility stays link-derived. Migration-008 parity: aglog_usage
// records per-use model telemetry and aglog_actor_remint is the explicit
// legacy-actor re-mint, both through the same domain functions the CLI
// uses.
func NewMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "aglog", Version: aglogVersion}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_query",
		Description: "Hybrid search (vector + term fallback) over Knowledge and Activity documents in the agent activity graph. Returns structured hits: id, type, statement/summary, at, about (concept labels). Only prose classes are embedded — the migration-007 Artifact envelope is identifier-shaped, so discover artifacts through aglog_artifact/aglog_link and the graph, not search. Activity.references and Knowledge.references are external-object edges, not search text.",
	}, mcpQueryTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_log",
		Description: "Record one Activity in the active session (kind: decide|document|fix|implement|investigate|verify). actors are attribution entries (name, or name:type to create a new actor with explicit provenance; absent = the session's primary actor; name an agent with its owner-qualified form — a bare re-minted legacy name is refused naming the qualified id). artifacts and locator are produced Artifact locators (path/ARN/URI — the generic migration-007 identity); use aglog_artifact to attach kind/label/properties to one. references are Artifact ids the activity is ABOUT (Activity.references, validated to exist), distinct from produced. repo requires artifacts/locator or commit; commit (a repo-state pin) cannot be combined with artifacts/locator. at is an optional explicit RFC3339 timestamp, normalized to UTC whole seconds and shared by the Activity and every artifact this call creates; invalid values are rejected before any write. There is no project/session parameter: project visibility is link-derived — an in-scope activity's produced/references edges bring artifacts into the project graph.",
		InputSchema: mcpLogInSchema,
	}, mcpLogTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_know",
		Description: "Record a durable lesson (Knowledge), attributed to the active session's last activity. about names Concepts; references are Artifact ids the lesson is about (Knowledge.references, validated to exist) — the migration-007 external-object edge, distinct from about. at is an optional explicit RFC3339 timestamp, normalized to UTC whole seconds, for the Knowledge; invalid values are rejected before any write. Project visibility is link-derived through discovered_in and references; there is no project parameter.",
		InputSchema: mcpKnowInSchema,
	}, mcpKnowTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_artifact",
		Description: "Upsert one generic external-object Artifact by locator (path/ARN/URI — migration 007's stable identity, ArtifactID = sha256(locator)[:16]). kind and locator are required; label (display name) and properties (any JSON value — object, array, scalar or null — stored as sys:JSON) are optional. at is an optional explicit RFC3339 timestamp, normalized to UTC whole seconds: it is asserted on create and upsert (an upsert with at replaces the stored Artifact.at), while omitting it preserves the stored value. Invalid at values are rejected before any write. Artifact.references (Set) and Artifact.part_of (single containment) are object-graph edges created with aglog_link. There is no project/session parameter and no synthetic activity: project visibility is link-derived — attach the artifact from an in-scope Activity/Knowledge with aglog_log references/locator or aglog_link.",
		InputSchema: mcpArtifactInSchema,
	}, mcpArtifactTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_link",
		Description: "Create one edge between existing documents, mirroring the CLI's `aglog link` (subject, predicate, object; same whitelist, existence checks and atomic WOQL mutation). predicate must be one of the CLI's curatable rels: " + allowedPredicates() + ". references (Set) creates Activity/Knowledge/Artifact → Artifact edges; part_of (single) creates Activity→Activity or Artifact→Artifact containment — the migration-007 edges agents use for Artifact.references, Artifact.part_of and Knowledge.references. The graph renders 21 link.rel values: the 16 curatable rels above plus structural rels operated_by (the 16th), provider, model, activity and instance_of (migration 008); references is the 17th graph rel, while operated_by is structural tenancy and deliberately not curatable. A ModelUsage subject is refused with the exact error 'ModelUsage is not a valid link subject' (migration 008: a usage record is structural telemetry — its session/model links are never rewirable, and the stored ModelUsage.session is left unchanged). Project visibility is link-derived: linking an in-scope Activity/Knowledge to an Artifact brings it plus its references/part_of closure into that project's graph. parent (single) is the hierarchy rel on BOTH ends: Session→Session delegation (set by aglog_session_start --parent) and, migration 009, Concept→Concept (single-valued with replace semantics: re-linking re-parents); an in-scope concept pulls its whole parent chain into the project view, and a concept with children is not an orphan.",
		InputSchema: mcpLinkInSchema,
	}, mcpLinkTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_usage",
		Description: "Record one runtime model usage (migration 008), the MCP twin of `aglog usage add`. Upserts the shared Provider and Model nodes (identity: provider slug, and the provider+model slug pair — the same model name under two providers is two Models) and appends exactly ONE per-use ModelUsage in the same transaction: every call is a new use with a distinct runtime id, never an upsert on model+session+reasoning — even identical provider/model/session/reasoning/at values produce distinct usages. Upserts are slug-identity, last-write-wins on non-empty display names and endpoint/kind metadata (single operator today; deterministic for a future multi-client case). This tool never modifies the legacy Session.model/Session.provider strings — those are maintained only by session start; a session's authoritative model set is its ModelUsage records, not the legacy strings. session resolution: explicit session, else the activity's session, else the active .aglog-session.json; an activity must belong to the resolved session. at is an optional strict RFC3339 timestamp normalized to UTC whole seconds (default now UTC); invalid values are rejected before any write. provider_endpoint is trimmed and must be an absolute http/https URL with a non-empty host (userinfo/query/fragment rejected; stored exactly after trimming). reasoning_level is a provider-specific free string, not an enum. telemetry is an arbitrary JSON value (object, array, scalar or null) stored as sys:JSON with exact number fidelity — reserved for token/cost data, not projected into the graph. Provider/Model are shared nodes: link-scoped in project graphs (visible only when an in-scope usage reaches them), globally discoverable in All-Projects.",
		InputSchema: mcpUsageInSchema,
	}, mcpUsageTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_actor_remint",
		Description: "Explicitly re-mint a legacy unqualified agent actor to its owner-qualified id (migration 008), the MCP twin of `aglog actor remint`. from must be exactly Actor/<slug>; to must be Actor/<owner-slug>/<agent-slug> with the SAME agent slug; the owner must already exist as a human actor (tenancy is never implicitly minted). One atomic transaction preserves the actor's type/name/description/identities/instance_of, re-keys identity entries to the target (old entry documents deleted), rewrites Session.actor, Activity.actors and Actor.operated_by (owned agents re-home to the human owner, never to the non-human target), deletes the old id and repairs .aglog-session.json. A target that already exists while the source exists is a collision and is refused — never merged or overwritten — EXCEPT the rebirth repair: when the existing target is the same-slug non-human actor of the same type under the owner implied by --to (e.g. a stale process re-created the bare legacy id after the re-mint), the same call repairs it — re-points sessions/activities/children and deletes the reborn source while the target keeps its own identity (repair:true in the result; an empty operated_by is filled). Re-running the same from/to after the source is gone is the idempotent no-op that also repairs bare and handle-valued state entries. dry_run validates and reports the same plan with zero writes. External references and old commit-pinned reads keep the old id and require operator updates.",
		InputSchema: mcpRemintInSchema,
	},
		mcpActorRemintTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_harness_rm",
		Description: "Delete an orphaned AgentHarness node, the MCP twin of `aglog harness rm`. id must be exactly AgentHarness/<slug>; the delete refuses when any Actor.instance_of still references the harness (the error names the referencing actors) and is one atomic WOQL mutation. dry_run validates and reports the same result with zero writes. This is a narrow cleanup for stale harness nodes left by re-mints/rebirths, not a general document delete: non-harness ids, malformed ids and referenced harnesses are all refused.",
	}, mcpHarnessRmTool)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "aglog_session",
		Description: "Start or end a work session in this directory. start names the primary actor (actor, actor_type: agent|human|automation, default agent) — name an agent with its owner-qualified form (owner/agent or the exact Actor/<owner-slug>/<agent-slug> id); a bare agent name whose legacy id was re-minted is refused by the bare-agent guard with the qualified form named, and humans stay bare — and binds the session to .aglog-session.json exactly as the CLI; end stamps ended_at and refuses further log/know until a new start. start also carries the migration-008 telemetry: model and provider maintain the LEGACY Session.model/Session.provider strings; provider with model upserts the shared Provider/Model nodes and (with reasoning_level) creates exactly one session-level ModelUsage at started_at — reasoning_level requires both model and provider, and provider_endpoint/provider_kind are provider metadata. harness names the AgentHarness for a non-human actor (sets/updates Actor.instance_of; derived from the actor slug when omitted for an agent/automation without one). Record additional per-use model telemetry with aglog_usage — it never touches the legacy strings. Sessions bind actor/project only — migration-007 Artifacts are not session-scoped; their project visibility is link-derived through Activity/Knowledge references/produced and aglog_link.",
		InputSchema: mcpSessionInSchema,
	}, mcpSessionTool)
	return s
}

// CmdMCP runs the MCP stdio server (plan Task 19b): newline-delimited
// JSON-RPC on stdin/stdout, spawned on demand by a harness (no daemon —
// the same spawn model as the desktop app's server launcher, FR-18).
// EOF on stdin (a harness exiting without a goodbye) ends the session
// and the process exits 0.
func CmdMCP(args []string) error {
	if len(args) > 0 {
		return errors.New("usage: aglog mcp (MCP stdio server; no arguments)")
	}
	return NewMCPServer().Run(context.Background(), &mcp.StdioTransport{})
}
