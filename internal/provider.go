package internal

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Migration 008 runtime shared-telemetry upserts. Provider, Model and
// AgentHarness identity is slug-based; the write surfaces share these
// helpers so session start, usage add and (later) MCP cannot drift on
// validation or stored document shape.

// nonBlank reports whether s has any non-whitespace content. Names and
// metadata use this as their emptiness check; the stored value itself is
// never trimmed (except provider endpoint, whose contract explicitly
// trims).
func nonBlank(s string) bool { return strings.TrimSpace(s) != "" }

// providerModelPlan is the validated provider/model identity and metadata
// for one write. ProviderSet/ModelSet reflect NON-EMPTY supplied names;
// ProviderID/ModelID are derived only when the corresponding name can form
// an identity (Model requires a provider).
type providerModelPlan struct {
	ProviderName string
	ModelName    string
	ProviderSet  bool
	ModelSet     bool
	ProviderID   string
	ModelID      string
	Endpoint     string
	EndpointSet  bool
	Kind         string
	KindSet      bool
}

// planProviderModel validates the provider/model/metadata combination
// before any write. It enforces the cross-field rules: provider metadata
// without a provider is refused, Model identity requires a provider, and
// names that cannot form a slug are errors when they are meant to mint a
// Provider/Model (a model without a provider stays legacy-only and is not
// an error).
func planProviderModel(provider, model, endpoint, kind string) (providerModelPlan, error) {
	plan := providerModelPlan{
		ProviderName: provider,
		ModelName:    model,
		ProviderSet:  nonBlank(provider),
		ModelSet:     nonBlank(model),
		Kind:         kind,
		KindSet:      nonBlank(kind),
	}
	if !plan.ProviderSet {
		if nonBlank(endpoint) {
			return plan, errors.New("provider endpoint requires a provider")
		}
		if plan.KindSet {
			return plan, errors.New("provider kind requires a provider")
		}
		// A model without a provider is legacy-only; its name cannot form
		// Model identity, so there is nothing more to validate.
		return plan, nil
	}
	providerID, err := ProviderID(provider)
	if err != nil {
		return plan, err
	}
	plan.ProviderID = providerID
	if ep, supplied, err := normalizeProviderEndpoint(endpoint); err != nil {
		return plan, err
	} else {
		plan.Endpoint, plan.EndpointSet = ep, supplied
	}
	if plan.ModelSet {
		modelID, err := ModelID(providerID, model)
		if err != nil {
			return plan, err
		}
		plan.ModelID = modelID
	}
	return plan, nil
}

// normalizeProviderEndpoint applies the migration-008 endpoint contract:
// trim surrounding whitespace; require an absolute http/https URL with a
// non-empty host; allow only scheme, host, optional port and path; reject
// userinfo, query and fragment. The returned value is exactly the trimmed
// input (no further normalization). supplied=false means the endpoint was
// empty after trimming and must preserve the stored value.
func normalizeProviderEndpoint(raw string) (endpoint string, supplied bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, nil
	}
	u, perr := url.Parse(s)
	if perr != nil {
		return "", true, fmt.Errorf("invalid provider endpoint %q: %w", raw, perr)
	}
	scheme := strings.ToLower(u.Scheme)
	if !u.IsAbs() || (scheme != "http" && scheme != "https") {
		return "", true, fmt.Errorf("invalid provider endpoint %q: must be an absolute http/https URL", raw)
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", true, fmt.Errorf("invalid provider endpoint %q: URL must include a host", raw)
	}
	if u.User != nil {
		return "", true, fmt.Errorf("invalid provider endpoint %q: userinfo is not allowed", raw)
	}
	if u.ForceQuery || u.RawQuery != "" {
		return "", true, fmt.Errorf("invalid provider endpoint %q: query strings are not allowed", raw)
	}
	// strings.Contains catches the trailing-"#" form whose parsed Fragment
	// is empty; encoded %23 in a path is untouched.
	if u.Fragment != "" || strings.Contains(s, "#") {
		return "", true, fmt.Errorf("invalid provider endpoint %q: fragments are not allowed", raw)
	}
	return s, true, nil
}

// cloneDocShallow is a shallow copy of a stored document for merge-then-full-
// replacement upserts. sys:JSON values are immutable after decode, so a
// shallow copy is sufficient.
func cloneDocShallow(doc map[string]any) map[string]any {
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		out[k] = v
	}
	return out
}

// upsertProvider adds the Provider document for a supplied non-empty name
// to b. Existing documents keep their id and unspecified metadata; a
// non-empty name always updates the display name (empty names are never
// sent here — provider-only and provider+model both supply one). The write
// itself happens in the caller's single transaction.
func upsertProvider(c *Client, b *writeBatch, plan providerModelPlan) (string, error) {
	if !plan.ProviderSet {
		return "", nil
	}
	id := plan.ProviderID
	doc := map[string]any{"@type": "Provider", "@id": id, "name": plan.ProviderName}
	existing, found, err := c.GetOne(id)
	if err != nil {
		return "", err
	}
	if found {
		if typeOf(existing) != "Provider" {
			return "", fmt.Errorf("%s exists with type %q, not Provider", id, typeOf(existing))
		}
		doc = cloneDocShallow(existing)
		doc["@type"] = "Provider"
		doc["@id"] = id
		doc["name"] = plan.ProviderName
	}
	if plan.EndpointSet {
		doc["endpoint"] = plan.Endpoint
	}
	if plan.KindSet {
		doc["kind"] = plan.Kind
	}
	b.add(doc)
	return id, nil
}

// upsertModel adds the Model document for a validated provider+model pair.
// Model identity is (provider slug, model slug); a non-empty model name
// updates the display name while the provider edge stays the identity's
// provider. A pre-existing Model whose provider edge disagrees is a hard
// error, never an identity rewrite.
func upsertModel(c *Client, b *writeBatch, plan providerModelPlan) (string, error) {
	if !plan.ProviderSet || !plan.ModelSet {
		return "", nil
	}
	id := plan.ModelID
	doc := map[string]any{"@type": "Model", "@id": id,
		"name": plan.ModelName, "provider": plan.ProviderID}
	existing, found, err := c.GetOne(id)
	if err != nil {
		return "", err
	}
	if found {
		if typeOf(existing) != "Model" {
			return "", fmt.Errorf("%s exists with type %q, not Model", id, typeOf(existing))
		}
		if got := str(existing, "provider"); got != "" && got != plan.ProviderID {
			return "", fmt.Errorf("%s already references provider %q, want %q — refusing to rewrite identity",
				id, got, plan.ProviderID)
		}
		doc = cloneDocShallow(existing)
		doc["@type"] = "Model"
		doc["@id"] = id
		doc["name"] = plan.ModelName
		doc["provider"] = plan.ProviderID
	}
	b.add(doc)
	return id, nil
}

// upsertHarness adds an AgentHarness document for a non-empty harness
// name. Identity is AgentHarness/<slug>; a non-empty name updates the
// display name and never clears it.
func upsertHarness(c *Client, b *writeBatch, name string) (string, error) {
	id, err := AgentHarnessID(name)
	if err != nil {
		return "", err
	}
	doc := map[string]any{"@type": "AgentHarness", "@id": id, "name": name}
	existing, found, err := c.GetOne(id)
	if err != nil {
		return "", err
	}
	if found {
		if typeOf(existing) != "AgentHarness" {
			return "", fmt.Errorf("%s exists with type %q, not AgentHarness", id, typeOf(existing))
		}
		doc = cloneDocShallow(existing)
		doc["@type"] = "AgentHarness"
		doc["@id"] = id
		doc["name"] = name
	}
	b.add(doc)
	return id, nil
}

// lastActorSegment returns the final slash-separated actor-id segment
// (Actor/owner/agent -> agent; Actor/hermes -> hermes), the harness
// derivation input.
func lastActorSegment(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}
