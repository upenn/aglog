package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// Slugify normalizes a human label into a stable id fragment: lowercase
// (Go's case folding — every spelling of one declared name collapses to
// the same fragment), any non-alphanumeric character acts as a separator
// (collapses to one hyphen; leading/trailing separators are trimmed).
// This is the IDENTITY normalization of the graph: the returned slug is
// a join key (Repository, Concept, Actor, Project), so its behavior is
// load-bearing and pinned by test — a change here forks existing nodes.
func Slugify(s string) string {
	var b strings.Builder
	lastHyphen := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastHyphen = false
		default: // separator: space, punctuation, symbols, …
			if b.Len() > 0 && !lastHyphen {
				b.WriteByte('-')
				lastHyphen = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// ArtifactID derives a deterministic id from an artifact locator. ARNs
// (and any other stable locator) are stable ids by construction.
func ArtifactID(locator string) string {
	sum := sha256.Sum256([]byte(locator))
	return "Artifact/" + hex.EncodeToString(sum[:])[:16]
}

// ProjectID derives a project node id from a declared name: the canonical
// slug (casefold + separator collapse) under the Project/ prefix. The slug
// is the node's STABLE identity — minted once at creation, never
// re-derived after a rename (the label may change; the id may not; the
// names-history set carries the progression). A name that normalizes to
// an empty slug is refused: no project node can live at "Project/".
func ProjectID(name string) (string, error) {
	slug := Slugify(name)
	if slug == "" {
		return "", fmt.Errorf("project name %q normalizes to an empty slug — a project needs at least one letter or digit", name)
	}
	return "Project/" + slug, nil
}

// --- migration 008 shared-telemetry identities ------------------------------
//
// Provider, Model and AgentHarness follow the ProjectID convention: the
// slug is the stable identity, and a name that normalizes to an empty slug
// is refused rather than minting a node at a bare prefix.

// ProviderID derives Provider/<provider-slug> from a provider name.
func ProviderID(name string) (string, error) {
	slug := Slugify(name)
	if slug == "" {
		return "", fmt.Errorf("provider name %q normalizes to an empty slug — a provider needs at least one letter or digit", name)
	}
	return "Provider/" + slug, nil
}

// ModelID derives Model/<provider-slug>/<model-slug> from a provider (its
// id or declared name) and a model name. The provider reference MUST be the
// Provider/<provider-slug> node id, so the id fragment is reused when the
// caller passes a Provider id; a bare provider name is slugged with the
// same identity normalization.
func ModelID(provider, modelName string) (string, error) {
	providerSlug := strings.TrimPrefix(strings.TrimSpace(provider), "Provider/")
	providerSlug = Slugify(providerSlug)
	if providerSlug == "" {
		return "", fmt.Errorf("provider %q normalizes to an empty slug — a model needs a provider with at least one letter or digit", provider)
	}
	modelSlug := Slugify(modelName)
	if modelSlug == "" {
		return "", fmt.Errorf("model name %q normalizes to an empty slug — a model needs at least one letter or digit", modelName)
	}
	return "Model/" + providerSlug + "/" + modelSlug, nil
}

// AgentHarnessID derives AgentHarness/<harness-slug> from a harness name.
func AgentHarnessID(name string) (string, error) {
	slug := Slugify(name)
	if slug == "" {
		return "", fmt.Errorf("agent harness name %q normalizes to an empty slug — a harness needs at least one letter or digit", name)
	}
	return "AgentHarness/" + slug, nil
}

// ModelUsageID is the migration-008 backfill's deterministic ModelUsage id:
// the existing hashID construction over (session id, model id), giving
// ModelUsage/<16-hex>. Runtime usages do NOT use this — they take the
// server-minted UuidV7 path (omit @id on insert). Reusing the deterministic
// id makes a resumed backfill exact and idempotent.
func ModelUsageID(sessionID, modelID string) string {
	return hashID("ModelUsage", sessionID, modelID)
}

// BackfillModelUsageID is an explicit-name alias for ModelUsageID.
func BackfillModelUsageID(sessionID, modelID string) string {
	return ModelUsageID(sessionID, modelID)
}

// --- actor ids (migration 006: identity handles + operated_by tenancy) -------
//
// The Actor id scheme encodes tenancy at MINT time:
//
//	human actors and tenant-less agents:  Actor/<slug>
//	owned agents:                          Actor/<owner-slug>/<agent-slug>
//
// The owner slug is the OWNER NODE's canonical slug (its id fragment), so
// the same-named agent under two owners mints two distinct ids by
// construction ("agent X of user A" ≠ "agent X of user B") while the same
// agent declared by the owner's name OR by any of the owner's identity
// handles still upserts to the SAME id. Ids are minted once and never
// re-derived (the ProjectID rule); the adopted tenant-less Actor/hermes
// keeps its legacy id with tenancy carried by the operated_by edge.

// ActorID derives the tenant-less actor node id from a declared name
// (Actor/<slug>). A name containing "/" is refused — the owner-qualified
// form "owner/agent" belongs to OwnedActorID, and a multi-segment name
// must never silently slug-collapse into a tenant-less id. A name that
// normalizes to an empty slug is refused (the ProjectID rule).
func ActorID(name string) (string, error) {
	if strings.Contains(name, "/") {
		return "", fmt.Errorf("actor name %q carries '/' — the owner-qualified form is owner/agent (e.g. --actor owner/agent:%s)",
			name, allowedActorTypes())
	}
	slug := Slugify(name)
	if slug == "" {
		return "", fmt.Errorf("actor name %q normalizes to an empty slug — an actor needs at least one letter or digit", name)
	}
	return "Actor/" + slug, nil
}

// OwnedActorID derives the owner-qualified agent id from the OWNER NODE id
// and the agent's declared name: Actor/<owner-slug>/<agent-slug>. The
// owner must be a tenant-less actor id (Actor/<slug> — humans never carry
// an owner themselves), and the agent name must normalize to a non-empty
// slug.
func OwnedActorID(ownerID, agentName string) (string, error) {
	ownerSlug := strings.TrimPrefix(ownerID, "Actor/")
	if ownerSlug == "" || ownerSlug == ownerID || strings.Contains(ownerSlug, "/") {
		return "", fmt.Errorf("owner %q must be a tenant-less actor id (Actor/<slug>)", ownerID)
	}
	slug := Slugify(agentName)
	if slug == "" {
		return "", fmt.Errorf("agent name %q normalizes to an empty slug — an agent needs at least one letter or digit", agentName)
	}
	return "Actor/" + ownerSlug + "/" + slug, nil
}

// IdentityEntryID derives the deterministic id of one identity-handle entry
// from its own data: (actor id, handle, context) — the NameEntryID
// convention, so declaring the same handle twice is the same entry (the
// Set edge dedupes) while the same handle in a different context — or on a
// different actor — is a distinct entry.
func IdentityEntryID(actorID, handle, context string) string {
	return hashID("IdentityEntry", actorID, handle, context)
}

// --- deterministic seed ids (the fixture/acceptance path) --------------------
//
// RUNTIME writes stay UuidV7-honest: two identical summaries at different
// times are two real activities, and the server mints a fresh time-ordered
// id per write. The SEED path — acceptance runs and fixtures that re-play
// the same event against the same database — derives the id from the
// event's IDENTITY instead, so the same seed input twice is the SAME node
// (the UuidV7 @key accepts caller-supplied ids; a duplicate insert is
// absorbed by the write batch's idempotent race recovery). The live DB's
// 14 identical "built the aglog CLI" acceptance activities are exactly
// the disease this cures: fresh ids on every pass, forever.

// SeedActivityID derives the deterministic id of a seeded Activity from
// its identity: (kind, summary, produced ids, mention ids, reference ids).
// The sets are sorted — mention/argument order is not identity — and the
// components are NUL-joined (ids cannot contain NUL; a NUL inside a summary
// could alias identities, which the operator-driven seed path accepts
// deliberately). The session is deliberately NOT part of the identity: a
// seeded event is identified by WHAT it says, not which run said it — that
// is what makes re-seeding idempotent across sessions. The external-object
// reference set (migration 007) IS part of the identity: an activity about
// instance A must not converge with an otherwise-identical one about
// instance B.
func SeedActivityID(kind, summary string, produced, mentions, references []string) string {
	parts := []string{kind, summary, joinSorted(produced), joinSorted(mentions)}
	// Pre-007 compatibility: the reference component is appended only when
	// non-empty. An activity without external-object references must keep
	// the exact id the pre-007 algorithm (kind, summary, produced, mentions)
	// produced; appending an empty component would change every seeded id.
	if len(references) > 0 {
		parts = append(parts, joinSorted(references))
	}
	return hashID("Activity", parts...)
}

// SeedKnowledgeID derives the deterministic id of a seeded Knowledge from
// (statement, about ids). Detail is a payload, not identity; supersedes/
// discovered_in are run-relative curation, not identity.
func SeedKnowledgeID(statement string, about []string) string {
	return hashID("Knowledge", statement, joinSorted(about))
}

// NameEntryID derives the deterministic id of one names-history entry
// from its own data: (project id, name, valid_from, valid_to) — the
// interval is part of the identity, so a name re-used in a later interval
// is a distinct entry.
func NameEntryID(projectID, name, validFrom, validTo string) string {
	return hashID("NameEntry", projectID, name, validFrom, validTo)
}

// hashID derives a deterministic document id — sha256 over the NUL-joined
// parts, hex prefix 16 — the ArtifactID convention (a 64-bit collision
// floor is ample for per-database seed and history identities, and the
// same shape keeps every hash-derived id in the graph uniform).
func hashID(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + "/" + hex.EncodeToString(sum[:])[:16]
}

// joinSorted renders an id set order-independently: sorted copy, NUL-joined.
func joinSorted(ids []string) string {
	s := append([]string(nil), ids...)
	sort.Strings(s)
	return strings.Join(s, "\x00")
}
