package internal

import "encoding/json"

// Typed document model. All layers above the client consume these types
// (Engineering standards → Encapsulation). map[string]any exists only inside
// the client wire layer and in outbound payload literals. Each type owns its
// wire representation: parse* ingests a raw document, Raw()/MarshalJSON emit it.

// Document is the interface implemented by every stored graph document type.
type Document interface {
	ID() string
	Type() string
}

// --- Actor (Task 18g: the Agent class generalized to Actor) ---

type Actor struct {
	id, name, description, actorType string
	// identities (migration 006) are the identity-handle references — one
	// IdentityEntry id per handle the actor is known by. `name` stays the
	// display label; the identity set is the RESOLUTION surface.
	identities []string
	// operatedBy (migration 006) is the tenancy edge — the human actor
	// whose context this agent runs in. Empty for humans and tenant-less
	// agents ("" = the wire omits it).
	operatedBy string
	// instanceOf (migration 008) is the AgentHarness this agent actor
	// runs. Empty for humans and agents without a harness ("" = the wire
	// omits it). Harness identity is not tenancy.
	instanceOf string
}

func (d Actor) ID() string           { return d.id }
func (d Actor) Type() string         { return "Actor" }
func (d Actor) Name() string         { return d.name }
func (d Actor) Description() string  { return d.description }
func (d Actor) ActorType() string    { return d.actorType }
func (d Actor) Identities() []string { return d.identities }
func (d Actor) OperatedBy() string   { return d.operatedBy }
func (d Actor) InstanceOf() string   { return d.instanceOf }

func parseActor(raw map[string]any) Actor {
	return Actor{id: str(raw, "@id"), name: str(raw, "name"), description: str(raw, "description"),
		actorType: str(raw, "actor_type"), identities: idList(raw, "identities"),
		operatedBy: str(raw, "operated_by"), instanceOf: str(raw, "instance_of")}
}

// Raw always emits actor_type: provenance (human|agent|automation) is part
// of the actor's identity and must never be written by omission — the
// schema-level "agent" default only covers documents migrated from Agent.
// The migration-006 fields are emitted when set and omitted when empty
// (the additive-wire rule; the engine treats the Set as optional-on-insert).
func (d Actor) Raw() map[string]any {
	raw := map[string]any{"@type": "Actor", "@id": d.id, "name": d.name, "actor_type": d.actorType}
	if d.description != "" {
		raw["description"] = d.description
	}
	if len(d.identities) > 0 {
		raw["identities"] = d.identities
	}
	if d.operatedBy != "" {
		raw["operated_by"] = d.operatedBy
	}
	if d.instanceOf != "" {
		raw["instance_of"] = d.instanceOf
	}
	return raw
}

func (d Actor) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Project ---

type Project struct {
	id, name, description, status, startedAt string
	repositories                             []string
	// coMentions are the Project↔Project co_mention edges (migration
	// 004): derived when one write mentions 2+ projects, curatable via
	// the link whitelist, canonicalized one edge per pair.
	coMentions []string
	// names (migration 005) are the identity-history references — one
	// NameEntry id per PAST name with its validity interval. The CURRENT
	// name is the `name` property; history entries are closed intervals.
	names []string
}

func (d Project) ID() string             { return d.id }
func (d Project) Type() string           { return "Project" }
func (d Project) Name() string           { return d.name }
func (d Project) Description() string    { return d.description }
func (d Project) Status() string         { return d.status }
func (d Project) StartedAt() string      { return d.startedAt }
func (d Project) Repositories() []string { return d.repositories }
func (d Project) CoMentions() []string   { return d.coMentions }
func (d Project) Names() []string        { return d.names }

func parseProject(raw map[string]any) Project {
	return Project{id: str(raw, "@id"), name: str(raw, "name"), description: str(raw, "description"),
		status: str(raw, "status"), startedAt: str(raw, "started_at"),
		repositories: idList(raw, "repositories"), coMentions: idList(raw, "co_mention"),
		names: idList(raw, "names")}
}

func (d Project) Raw() map[string]any {
	raw := map[string]any{"@type": "Project", "@id": d.id, "name": d.name}
	if d.description != "" {
		raw["description"] = d.description
	}
	if d.status != "" {
		raw["status"] = d.status
	}
	if d.startedAt != "" {
		raw["started_at"] = d.startedAt
	}
	if len(d.repositories) > 0 {
		raw["repositories"] = d.repositories
	}
	if len(d.coMentions) > 0 {
		raw["co_mention"] = d.coMentions
	}
	if len(d.names) > 0 {
		raw["names"] = d.names
	}
	return raw
}

func (d Project) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- NameEntry (migration 005: project identity history) ---

// NameEntry is one PAST name of a project with its validity interval.
// The names-history convention: the set carries only CLOSED intervals
// (valid_to always set); the current name is the Project's `name` property.
type NameEntry struct {
	id                       string
	name, validFrom, validTo string
}

func (d NameEntry) ID() string        { return d.id }
func (d NameEntry) Type() string      { return "NameEntry" }
func (d NameEntry) Name() string      { return d.name }
func (d NameEntry) ValidFrom() string { return d.validFrom }
func (d NameEntry) ValidTo() string   { return d.validTo }

func parseNameEntry(raw map[string]any) NameEntry {
	return NameEntry{id: str(raw, "@id"), name: str(raw, "name"),
		validFrom: str(raw, "valid_from"), validTo: str(raw, "valid_to")}
}

func (d NameEntry) Raw() map[string]any {
	raw := map[string]any{"@type": "NameEntry", "@id": d.id, "name": d.name}
	if d.validFrom != "" {
		raw["valid_from"] = d.validFrom
	}
	if d.validTo != "" {
		raw["valid_to"] = d.validTo
	}
	return raw
}

func (d NameEntry) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- IdentityEntry (migration 006: actor identity handles) ---

// IdentityEntry is one handle an actor is known by in one development
// context (GitHub login, local username, PennKey, model name, ...). The
// actor's `name` stays the display label; the identities set is the
// RESOLUTION surface. Deliberately rhymes with NameEntry without its
// validity interval: a handle is a context-labeled alias, not a historical
// name — no valid_from/valid_to (schema.go documents the reasoning).
type IdentityEntry struct {
	id             string
	handle, ctxStr string
}

func (d IdentityEntry) ID() string      { return d.id }
func (d IdentityEntry) Type() string    { return "IdentityEntry" }
func (d IdentityEntry) Handle() string  { return d.handle }
func (d IdentityEntry) Context() string { return d.ctxStr }

func parseIdentityEntry(raw map[string]any) IdentityEntry {
	return IdentityEntry{id: str(raw, "@id"), handle: str(raw, "handle"), ctxStr: str(raw, "context")}
}

func (d IdentityEntry) Raw() map[string]any {
	raw := map[string]any{"@type": "IdentityEntry", "@id": d.id, "handle": d.handle}
	if d.ctxStr != "" {
		raw["context"] = d.ctxStr
	}
	return raw
}

func (d IdentityEntry) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Provider (migration 008: shared model-serving identity) ---

// Provider is one model-serving provider shared by every model served under
// its name. Identity is Provider/<slug> (Slugify(name)); endpoint/kind are
// optional non-secret metadata (credentials are never stored).
type Provider struct {
	id, name, endpoint, kind string
}

func (d Provider) ID() string       { return d.id }
func (d Provider) Type() string     { return "Provider" }
func (d Provider) Name() string     { return d.name }
func (d Provider) Endpoint() string { return d.endpoint }
func (d Provider) Kind() string     { return d.kind }

func parseProvider(raw map[string]any) Provider {
	return Provider{id: str(raw, "@id"), name: str(raw, "name"),
		endpoint: str(raw, "endpoint"), kind: str(raw, "kind")}
}

func (d Provider) Raw() map[string]any {
	raw := map[string]any{"@type": "Provider", "@id": d.id, "name": d.name}
	if d.endpoint != "" {
		raw["endpoint"] = d.endpoint
	}
	if d.kind != "" {
		raw["kind"] = d.kind
	}
	return raw
}

func (d Provider) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Model (migration 008: provider+model identity) ---

// Model is one model served by one Provider. Identity is the
// (provider, model) pair: Model/<provider-slug>/<model-slug>. The same model
// name under two providers is two nodes.
type Model struct {
	id, name, providerID string
}

func (d Model) ID() string         { return d.id }
func (d Model) Type() string       { return "Model" }
func (d Model) Name() string       { return d.name }
func (d Model) ProviderID() string { return d.providerID }

func parseModel(raw map[string]any) Model {
	return Model{id: str(raw, "@id"), name: str(raw, "name"), providerID: str(raw, "provider")}
}

func (d Model) Raw() map[string]any {
	return map[string]any{"@type": "Model", "@id": d.id, "name": d.name, "provider": d.providerID}
}

func (d Model) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- ModelUsage (migration 008: one use of one model) ---

// ModelUsage records one use of one Model in one Session, optionally tied to
// an Activity and carrying provider-specific reasoning/telemetry. Runtime
// ids are server-minted UuidV7s; the migration backfill uses the
// deterministic ModelUsageID(session, model). Model/session/at are required;
// reasoning_level, activity and telemetry are optional (absent when
// unknown — never invented).
type ModelUsage struct {
	id, modelID, sessionID, at string
	reasoningLevel, activityID string
	telemetry                  any
	hasTelemetry               bool
}

func (d ModelUsage) ID() string             { return d.id }
func (d ModelUsage) Type() string           { return "ModelUsage" }
func (d ModelUsage) ModelID() string        { return d.modelID }
func (d ModelUsage) SessionID() string      { return d.sessionID }
func (d ModelUsage) At() string             { return d.at }
func (d ModelUsage) ReasoningLevel() string { return d.reasoningLevel }
func (d ModelUsage) ActivityID() string     { return d.activityID }
func (d ModelUsage) Telemetry() any         { return d.telemetry }
func (d ModelUsage) HasTelemetry() bool     { return d.hasTelemetry || d.telemetry != nil }

func parseModelUsage(raw map[string]any) ModelUsage {
	telemetry, hasTelemetry := raw["telemetry"]
	return ModelUsage{id: str(raw, "@id"), modelID: str(raw, "model"),
		sessionID: str(raw, "session"), at: str(raw, "at"),
		reasoningLevel: str(raw, "reasoning_level"), activityID: str(raw, "activity"),
		telemetry: telemetry, hasTelemetry: hasTelemetry}
}

func (d ModelUsage) Raw() map[string]any {
	raw := map[string]any{"@type": "ModelUsage", "@id": d.id,
		"model": d.modelID, "session": d.sessionID, "at": d.at}
	if d.reasoningLevel != "" {
		raw["reasoning_level"] = d.reasoningLevel
	}
	if d.activityID != "" {
		raw["activity"] = d.activityID
	}
	if d.hasTelemetry || d.telemetry != nil {
		raw["telemetry"] = d.telemetry
	}
	return raw
}

func (d ModelUsage) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- AgentHarness (migration 008: the agent runtime/harness identity) ---

// AgentHarness is the runtime an agent actor runs (hermes, claude-code, …).
// Identity is AgentHarness/<slug>; harnesses are shared across humans, not
// per-user nodes.
type AgentHarness struct {
	id, name string
}

func (d AgentHarness) ID() string   { return d.id }
func (d AgentHarness) Type() string { return "AgentHarness" }
func (d AgentHarness) Name() string { return d.name }

func parseAgentHarness(raw map[string]any) AgentHarness {
	return AgentHarness{id: str(raw, "@id"), name: str(raw, "name")}
}

func (d AgentHarness) Raw() map[string]any {
	return map[string]any{"@type": "AgentHarness", "@id": d.id, "name": d.name}
}

func (d AgentHarness) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Session ---

type Session struct {
	id, actorID, projectID, repositoryID, startedAt, endedAt, summary, cwd string
	// Research telemetry (Task 18f): model/provider/parent are optional;
	// parent is the Session→Session delegation edge.
	model, provider, parentID string
}

func (d Session) ID() string           { return d.id }
func (d Session) Type() string         { return "Session" }
func (d Session) ActorID() string      { return d.actorID }
func (d Session) ProjectID() string    { return d.projectID }
func (d Session) RepositoryID() string { return d.repositoryID }
func (d Session) StartedAt() string    { return d.startedAt }
func (d Session) EndedAt() string      { return d.endedAt }
func (d Session) Summary() string      { return d.summary }
func (d Session) CWD() string          { return d.cwd }
func (d Session) Model() string        { return d.model }
func (d Session) Provider() string     { return d.provider }
func (d Session) ParentID() string     { return d.parentID }

func parseSession(raw map[string]any) Session {
	return Session{id: str(raw, "@id"), actorID: str(raw, "actor"), projectID: str(raw, "project"),
		repositoryID: str(raw, "repository"),
		startedAt:    str(raw, "started_at"), endedAt: str(raw, "ended_at"),
		summary: str(raw, "summary"), cwd: str(raw, "cwd"),
		model: str(raw, "model"), provider: str(raw, "provider"), parentID: str(raw, "parent")}
}

func (d Session) Raw() map[string]any {
	raw := map[string]any{"@type": "Session", "@id": d.id, "actor": d.actorID}
	if d.projectID != "" {
		raw["project"] = d.projectID
	}
	if d.repositoryID != "" {
		raw["repository"] = d.repositoryID
	}
	if d.startedAt != "" {
		raw["started_at"] = d.startedAt
	}
	if d.endedAt != "" {
		raw["ended_at"] = d.endedAt
	}
	if d.summary != "" {
		raw["summary"] = d.summary
	}
	if d.cwd != "" {
		raw["cwd"] = d.cwd
	}
	if d.model != "" {
		raw["model"] = d.model
	}
	if d.provider != "" {
		raw["provider"] = d.provider
	}
	if d.parentID != "" {
		raw["parent"] = d.parentID
	}
	return raw
}

func (d Session) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Activity ---

type Activity struct {
	id, kind, summary, detail, at, sessionID, partOf string
	mentions, produced, relatedTo, actors            []string
	// references (migration 007) are the external-object artifacts this
	// activity is about — the flexible Artifact envelope's inbound edge
	// (an AWS instance, an IAM role, ...). Set-typed; distinct from the
	// produced artifacts (what the activity created).
	references []string
	outcome    string
}

func (d Activity) ID() string          { return d.id }
func (d Activity) Type() string        { return "Activity" }
func (d Activity) Kind() string        { return d.kind }
func (d Activity) Summary() string     { return d.summary }
func (d Activity) Detail() string      { return d.detail }
func (d Activity) At() string          { return d.at }
func (d Activity) SessionID() string   { return d.sessionID }
func (d Activity) PartOf() string      { return d.partOf }
func (d Activity) Mentions() []string  { return d.mentions }
func (d Activity) Produced() []string  { return d.produced }
func (d Activity) RelatedTo() []string { return d.relatedTo }

// Actors is the activity-level attribution set (Task 18g): the actors who
// did this specific piece of work. The CLI resolves it explicitly at write
// time (default [session.actor]) so every stored activity is self-describing;
// the graph renders activity→actor edges only on deviation from the session
// primary.
func (d Activity) Actors() []string { return d.actors }
func (d Activity) Outcome() string  { return d.outcome }

// References is the external-object artifact set (migration 007): what the
// activity is about, distinct from what it produced.
func (d Activity) References() []string { return d.references }

// requiredSet normalizes a required Set-valued wire field to a non-nil
// slice. Spec §3.2 requires these fields to always render as arrays (possibly
// empty); TerminusDB does not persist an empty Set, so a read-back document
// may omit the property entirely. Normalizing at the parse/Raw boundary keeps
// the struct-backed read path (/timeline) emitting `[]` instead of `null` or
// an omitted key. Optional sets (e.g. Activity.actors) deliberately keep
// their nil/omitted semantics.
func requiredSet(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

func parseActivity(raw map[string]any) Activity {
	return Activity{id: str(raw, "@id"), kind: str(raw, "kind"), summary: str(raw, "summary"),
		detail: str(raw, "detail"), at: str(raw, "at"), sessionID: str(raw, "session"),
		partOf: str(raw, "part_of"), mentions: requiredSet(idList(raw, "mentions")),
		produced: requiredSet(idList(raw, "produced")), relatedTo: requiredSet(idList(raw, "related_to")),
		actors: idList(raw, "actors"), references: idList(raw, "references"),
		outcome: str(raw, "outcome")}
}

func (d Activity) Raw() map[string]any {
	raw := map[string]any{"@type": "Activity", "@id": d.id, "kind": d.kind, "summary": d.summary,
		"at": d.at, "session": d.sessionID, "mentions": requiredSet(d.mentions),
		"produced": requiredSet(d.produced), "related_to": requiredSet(d.relatedTo)}
	if d.detail != "" {
		raw["detail"] = d.detail
	}
	if d.partOf != "" {
		raw["part_of"] = d.partOf
	}
	// The EMPTY actors set is never written (Task 18g): the CLI always
	// resolves at least the session primary, so an absent set means "not
	// attributed by this writer" rather than "no actors".
	if len(d.actors) > 0 {
		raw["actors"] = d.actors
	}
	if len(d.references) > 0 {
		raw["references"] = d.references
	}
	if d.outcome != "" {
		raw["outcome"] = d.outcome
	}
	return raw
}

func (d Activity) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Concept ---

type Concept struct {
	id, label, description, parent string
}

func (d Concept) ID() string          { return d.id }
func (d Concept) Type() string        { return "Concept" }
func (d Concept) Label() string       { return d.label }
func (d Concept) Description() string { return d.description }

// ParentID is the concept hierarchy edge (migration 009) — the
// Concept→Concept parent, empty when the concept is top-level.
func (d Concept) ParentID() string { return d.parent }

func parseConcept(raw map[string]any) Concept {
	return Concept{id: str(raw, "@id"), label: str(raw, "label"), description: str(raw, "description"),
		parent: str(raw, "parent")}
}

func (d Concept) Raw() map[string]any {
	raw := map[string]any{"@type": "Concept", "@id": d.id, "label": d.label}
	if d.description != "" {
		raw["description"] = d.description
	}
	if d.parent != "" {
		raw["parent"] = d.parent
	}
	return raw
}

func (d Concept) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Knowledge ---

type Knowledge struct {
	id, statement, detail, at, discoveredIn, supersedes string
	about                                               []string
	// references (migration 007) are the external-object artifacts this
	// knowledge is about — the flexible Artifact envelope's inbound edge.
	references []string
}

func (d Knowledge) ID() string           { return d.id }
func (d Knowledge) Type() string         { return "Knowledge" }
func (d Knowledge) Statement() string    { return d.statement }
func (d Knowledge) Detail() string       { return d.detail }
func (d Knowledge) At() string           { return d.at }
func (d Knowledge) DiscoveredIn() string { return d.discoveredIn }
func (d Knowledge) About() []string      { return d.about }
func (d Knowledge) Supersedes() string   { return d.supersedes }

// References is the external-object artifact set (migration 007).
func (d Knowledge) References() []string { return d.references }

func parseKnowledge(raw map[string]any) Knowledge {
	return Knowledge{id: str(raw, "@id"), statement: str(raw, "statement"), detail: str(raw, "detail"),
		at: str(raw, "at"), discoveredIn: str(raw, "discovered_in"), supersedes: str(raw, "supersedes"),
		about: requiredSet(idList(raw, "about")), references: idList(raw, "references")}
}

func (d Knowledge) Raw() map[string]any {
	raw := map[string]any{"@type": "Knowledge", "@id": d.id, "statement": d.statement,
		"at": d.at, "about": requiredSet(d.about)}
	if d.detail != "" {
		raw["detail"] = d.detail
	}
	if d.discoveredIn != "" {
		raw["discovered_in"] = d.discoveredIn
	}
	if d.supersedes != "" {
		raw["supersedes"] = d.supersedes
	}
	if len(d.references) > 0 {
		raw["references"] = d.references
	}
	return raw
}

func (d Knowledge) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Artifact ---

// Artifact is the generic external-object envelope (migration 007): any
// addressable thing — a file, a commit, an AWS EC2 instance / IAM role /
// account / AMI, a future domain's object — is one Artifact keyed by its
// locator (ArtifactID is sha256(locator)[:16], so an ARN is a stable id).
// `kind` is the namespaced type discriminator ("aws:ec2:instance", ...);
// `label` is the optional human display name; `properties` is arbitrary
// JSON (sys:JSON); `references`/`part_of` are the object-graph edges the
// project-scoped graph closure walks. Deliberately UNEMBEDDED
// (identifier-shaped, the thin-type rule).
type Artifact struct {
	id, locator, kind, label, at, repositoryID string
	commit                                     string
	properties                                 any
	hasProperties                              bool
	references                                 []string
	partOf                                     string
}

func (d Artifact) ID() string           { return d.id }
func (d Artifact) Type() string         { return "Artifact" }
func (d Artifact) Locator() string      { return d.locator }
func (d Artifact) Kind() string         { return d.kind }
func (d Artifact) Label() string        { return d.label }
func (d Artifact) At() string           { return d.at }
func (d Artifact) RepositoryID() string { return d.repositoryID }
func (d Artifact) Commit() string       { return d.commit }
func (d Artifact) Properties() any      { return d.properties }
func (d Artifact) HasProperties() bool  { return d.hasProperties }
func (d Artifact) References() []string { return d.references }
func (d Artifact) PartOf() string       { return d.partOf }

func parseArtifact(raw map[string]any) Artifact {
	props, hasProps := raw["properties"]
	return Artifact{id: str(raw, "@id"), locator: str(raw, "locator"), kind: str(raw, "kind"),
		label: str(raw, "label"), at: str(raw, "at"), repositoryID: str(raw, "repository"),
		commit: str(raw, "commit"), properties: props, hasProperties: hasProps,
		references: idList(raw, "references"), partOf: str(raw, "part_of")}
}

func (d Artifact) Raw() map[string]any {
	raw := map[string]any{"@type": "Artifact", "@id": d.id, "locator": d.locator}
	if d.kind != "" {
		raw["kind"] = d.kind
	}
	if d.label != "" {
		raw["label"] = d.label
	}
	if d.at != "" {
		raw["at"] = d.at
	}
	if d.repositoryID != "" {
		raw["repository"] = d.repositoryID
	}
	if d.commit != "" {
		raw["commit"] = d.commit
	}
	if d.hasProperties {
		raw["properties"] = d.properties
	}
	if len(d.references) > 0 {
		raw["references"] = d.references
	}
	if d.partOf != "" {
		raw["part_of"] = d.partOf
	}
	return raw
}

func (d Artifact) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// --- Repository ---

type Repository struct {
	id, name, remote, path string
}

func (d Repository) ID() string     { return d.id }
func (d Repository) Type() string   { return "Repository" }
func (d Repository) Name() string   { return d.name }
func (d Repository) Remote() string { return d.remote }
func (d Repository) Path() string   { return d.path }

func parseRepository(raw map[string]any) Repository {
	return Repository{id: str(raw, "@id"), name: str(raw, "name"),
		remote: str(raw, "remote"), path: str(raw, "path")}
}

func (d Repository) Raw() map[string]any {
	raw := map[string]any{"@type": "Repository", "@id": d.id, "name": d.name}
	if d.remote != "" {
		raw["remote"] = d.remote
	}
	if d.path != "" {
		raw["path"] = d.path
	}
	return raw
}

func (d Repository) MarshalJSON() ([]byte, error) { return json.Marshal(d.Raw()) }

// activitiesAfter keeps activities whose At() is missing or >= cutoff
// (RFC 3339 strings compare lexically). No production path calls it: the
// graph/workstream days filter is pushed down to WOQL (woqlAtAfter, Gte on
// the typed xsd:dateTime). It is retained for tests — model_test pins its
// semantics and perfsmoke's oldFetchGraph (the pre-migration strategy
// reimplemented for before/after timing) filters with it — and as the
// client-side reference the WOQL pushdown must match.
func activitiesAfter(in []Activity, cutoff string) []Activity {
	out := []Activity{}
	for _, a := range in {
		if a.At() == "" || a.At() >= cutoff {
			out = append(out, a)
		}
	}
	return out
}

// knowledgeAfter keeps knowledge items whose At() is missing or >= cutoff.
// Test-only, like activitiesAfter: production day-windowing is the WOQL
// woqlAtAfter pushdown; these remain as the pinned reference semantics.
func knowledgeAfter(in []Knowledge, cutoff string) []Knowledge {
	out := []Knowledge{}
	for _, k := range in {
		if k.At() == "" || k.At() >= cutoff {
			out = append(out, k)
		}
	}
	return out
}
