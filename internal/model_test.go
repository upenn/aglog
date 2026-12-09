package internal

import (
	"encoding/json"
	"testing"
)

func TestActivityRoundTrip(t *testing.T) {
	a := parseActivity(map[string]any{
		"@type": "Activity", "@id": "Activity/a1",
		"kind": "fix", "summary": "patched parser", "detail": "regex guard",
		"at": "2026-11-30T10:00:00Z", "session": "Session/s1", "part_of": "Activity/a0",
		"mentions": []any{"Concept/sacct"}, "produced": []any{}, "related_to": []any{"Activity/a2"},
	})
	if a.ID() != "Activity/a1" || a.Type() != "Activity" || a.Kind() != "fix" ||
		a.Summary() != "patched parser" || a.Detail() != "regex guard" ||
		a.At() != "2026-11-30T10:00:00Z" || a.SessionID() != "Session/s1" ||
		a.PartOf() != "Activity/a0" || len(a.Mentions()) != 1 || a.Mentions()[0] != "Concept/sacct" ||
		len(a.Produced()) != 0 || len(a.RelatedTo()) != 1 {
		t.Fatalf("parse: %+v", a)
	}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if str(back, "@id") != "Activity/a1" || str(back, "kind") != "fix" || str(back, "session") != "Session/s1" {
		t.Fatalf("Raw round-trip lost fields: %v", back)
	}
}

func TestConceptRawOmitsEmptyOptionals(t *testing.T) {
	c := parseConcept(map[string]any{"@type": "Concept", "@id": "Concept/x", "label": "x"})
	if _, ok := c.Raw()["description"]; ok {
		t.Fatal("empty optional leaked into Raw()")
	}
}

// TestRequiredSetReadBack pins the §3.2 read-back contract for the
// struct-backed /timeline path: required Set-valued fields are always arrays,
// even when TerminusDB's ReadDocument omitted an empty Set. The optional
// Activity.actors set keeps its omission semantics.
func TestRequiredSetReadBack(t *testing.T) {
	a := parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "s", "at": "2026-11-30T10:00:00Z", "session": "Session/s1"})
	raw := a.Raw()
	for _, key := range []string{"mentions", "produced", "related_to"} {
		v, ok := raw[key].([]string)
		if !ok || v == nil || len(v) != 0 {
			t.Fatalf("Activity.Raw()[%q] = %#v, want non-nil empty []string", key, raw[key])
		}
	}
	if _, ok := raw["actors"]; ok {
		t.Fatal("Activity.Raw() must still omit an empty actors set")
	}

	k := parseKnowledge(map[string]any{"@id": "Knowledge/k1", "statement": "s",
		"at": "2026-11-30T10:00:00Z"})
	if v, ok := k.Raw()["about"].([]string); !ok || v == nil || len(v) != 0 {
		t.Fatalf("Knowledge.Raw()[about] = %#v, want non-nil empty []string", k.Raw()["about"])
	}

	// Marshal must produce [] rather than null for the required sets.
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"mentions", "produced", "related_to"} {
		arr, ok := back[key].([]any)
		if !ok || arr == nil || len(arr) != 0 {
			t.Fatalf("marshaled %s = %#v, want []", key, back[key])
		}
	}
}

func TestTypedFilters(t *testing.T) {
	acts := []Activity{
		parseActivity(map[string]any{"@id": "Activity/new", "at": "2026-11-29T10:00:00Z"}),
		parseActivity(map[string]any{"@id": "Activity/old", "at": "2026-01-01T10:00:00Z"}),
	}
	got := activitiesAfter(acts, "2026-11-01T00:00:00Z")
	if len(got) != 1 || got[0].ID() != "Activity/new" {
		t.Fatalf("activitiesAfter: %+v", got)
	}
	ks := []Knowledge{
		parseKnowledge(map[string]any{"@id": "Knowledge/new", "at": "2026-11-29T10:00:00Z"}),
	}
	if len(knowledgeAfter(ks, "2026-11-01T00:00:00Z")) != 1 {
		t.Fatal("knowledgeAfter dropped a valid item")
	}
}
