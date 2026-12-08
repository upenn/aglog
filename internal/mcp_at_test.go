package internal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpExplicitAtRaw  = "2026-12-08T09:03:00-05:00"
	mcpExplicitAtWant = "2026-12-08T14:03:00Z"
)

// setupMCPAtSession gives each MCP explicit-timestamp test a real throwaway
// graph and the same in-memory MCP client transport a harness uses.
func setupMCPAtSession(t *testing.T, project string) (*mcp.ClientSession, *Client) {
	t.Helper()
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", project}); err != nil {
		t.Fatal(err)
	}
	return newMCPSession(t), NewClient(LoadConfig())
}

// TestMCPExplicitAtSchemas is the schema-dump gate for the new optional MCP
// `at` argument. The full schemas are logged so a verbose run is also the
// operator-facing dump, not just an internal assertion.
func TestMCPExplicitAtSchemas(t *testing.T) {
	cs := newMCPSession(t)
	cases := []struct {
		name     string
		descWant []string
	}{
		{name: "aglog_log", descWant: []string{"RFC3339", "Activity", "artifacts"}},
		{name: "aglog_know", descWant: []string{"RFC3339", "Knowledge"}},
		{name: "aglog_artifact", descWant: []string{"RFC3339", "upsert"}},
	}
	dump := make(map[string]any, len(cases))
	for _, tc := range cases {
		schema, desc := mcpToolSchema(t, cs, tc.name)
		dump[tc.name] = schema
		if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
			t.Errorf("%s input schema must set additionalProperties:false, got %v", tc.name, schema["additionalProperties"])
		}
		props := mcpSchemaProps(t, schema)
		rawAt, ok := props["at"]
		if !ok {
			t.Errorf("%s schema missing optional at: %v", tc.name, props)
			continue
		}
		atSchema, ok := rawAt.(map[string]any)
		if !ok {
			t.Errorf("%s at schema = %T %v, want object", tc.name, rawAt, rawAt)
			continue
		}
		if typ, _ := atSchema["type"].(string); typ != "string" {
			t.Errorf("%s at type = %v, want string", tc.name, atSchema["type"])
		}
		if d, _ := atSchema["description"].(string); !strings.Contains(d, "RFC3339") {
			t.Errorf("%s at description must explain RFC3339 syntax: %q", tc.name, d)
		}
		for _, required := range mcpSchemaRequired(t, schema) {
			if required == "at" {
				t.Errorf("%s at must be optional, required = %v", tc.name, mcpSchemaRequired(t, schema))
			}
		}
		for _, want := range tc.descWant {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description must mention %q: %q", tc.name, want, desc)
			}
		}
	}
	b, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("explicit-at MCP input schema dump:\n%s", b)
}

func TestMCPLogExplicitAtStampsActivityAndCreatedArtifacts(t *testing.T) {
	cs, c := setupMCPAtSession(t, "MCP Explicit At Log")
	path := "/tmp/aglog-mcp-at/path.go"
	locator := "arn:aws:s3:::aglog-mcp-at-bucket"

	res := mcpCall(t, cs, "aglog_log", map[string]any{
		"kind":      "implement",
		"summary":   "explicit at over MCP",
		"artifacts": []string{path},
		"locator":   []string{locator},
		"at":        mcpExplicitAtRaw,
	})
	var out mcpLogOut
	mcpDecode(t, res, &out)

	act, found, err := c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != mcpExplicitAtWant {
		t.Fatalf("Activity.at = %q, want %q", got, mcpExplicitAtWant)
	}
	wantArtifacts := map[string]bool{
		ArtifactID(path):    true,
		ArtifactID(locator): true,
	}
	if len(out.Produced) != len(wantArtifacts) {
		t.Fatalf("produced = %v, want %v", out.Produced, wantArtifacts)
	}
	for _, id := range out.Produced {
		if !wantArtifacts[id] {
			t.Fatalf("unexpected produced artifact %s (all: %v)", id, out.Produced)
		}
		doc, found, err := c.GetOne(id)
		if err != nil || !found {
			t.Fatalf("artifact %s missing: found=%v err=%v", id, found, err)
		}
		if got := str(doc, "at"); got != mcpExplicitAtWant {
			t.Fatalf("artifact %s at = %q, want shared explicit %q", id, got, mcpExplicitAtWant)
		}
	}

	// The commit-artifact path inherits the same timestamp too.
	const commit = "mcp-at-c0ffee"
	res = mcpCall(t, cs, "aglog_log", map[string]any{
		"kind": "implement", "summary": "explicit at commit over MCP",
		"commit": commit, "at": mcpExplicitAtRaw,
	})
	mcpDecode(t, res, &out)
	act, found, err = c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("commit activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != mcpExplicitAtWant {
		t.Fatalf("commit Activity.at = %q, want %q", got, mcpExplicitAtWant)
	}
	commitDoc, found, err := c.GetOne(ArtifactID(commit))
	if err != nil || !found {
		t.Fatalf("commit artifact missing: found=%v err=%v", found, err)
	}
	if got := str(commitDoc, "at"); got != mcpExplicitAtWant {
		t.Fatalf("commit Artifact.at = %q, want shared explicit %q", got, mcpExplicitAtWant)
	}
}

func TestMCPLogInvalidAtWritesNothing(t *testing.T) {
	cs, c := setupMCPAtSession(t, "MCP Invalid At Log")
	path := "/tmp/aglog-mcp-at/invalid.go"
	locator := "arn:aws:s3:::aglog-mcp-at-invalid"

	// A bad reference is also present: strict `at` validation must win first,
	// exactly as CLI parseAt runs before reference validation.
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind":       "fix",
		"summary":    "must not land",
		"mentions":   []string{"at-invalid-mcp-log"},
		"artifacts":  []string{path},
		"locator":    []string{locator},
		"references": []string{"Artifact/does-not-exist"},
		"at":         "2026-12-08T14:03:00,123Z", // comma fraction: rejected
	}, "invalid --at timestamp")

	if acts := mustList(t, c, "Activity"); len(acts) != 0 {
		t.Fatalf("invalid at left %d activities behind", len(acts))
	}
	if arts := mustList(t, c, "Artifact"); len(arts) != 0 {
		t.Fatalf("invalid at left %d artifacts behind", len(arts))
	}
	if _, found, err := c.GetOne("Concept/at-invalid-mcp-log"); err != nil || found {
		t.Fatalf("invalid at left the mention concept behind: found=%v err=%v", found, err)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state: found=%v err=%v", found, err)
	}
	if st.LastActivityID != "" {
		t.Fatalf("invalid at advanced state last_activity_id to %q", st.LastActivityID)
	}
}

func TestMCPKnowExplicitAt(t *testing.T) {
	cs, c := setupMCPAtSession(t, "MCP Explicit At Know")
	res := mcpCall(t, cs, "aglog_know", map[string]any{
		"statement": "explicit at knowledge over MCP",
		"about":     []string{"mcp-at-know"},
		"at":        "2026-12-08t09:03:00.987-05:00", // lowercase t + fraction + offset
	})
	var out mcpKnowOut
	mcpDecode(t, res, &out)
	doc, found, err := c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("knowledge missing: found=%v err=%v", found, err)
	}
	if got := str(doc, "at"); got != mcpExplicitAtWant {
		t.Fatalf("Knowledge.at = %q, want %q", got, mcpExplicitAtWant)
	}
}

func TestMCPKnowInvalidAtWritesNothing(t *testing.T) {
	cs, c := setupMCPAtSession(t, "MCP Invalid At Know")

	mcpExpectError(t, cs, "aglog_know", map[string]any{
		"statement":  "must not land",
		"about":      []string{"at-invalid-mcp-know"},
		"references": []string{"Artifact/does-not-exist"},
		"at":         "2026-12-08T14:03:00+24:00", // out-of-range offset
	}, "invalid --at timestamp")

	if docs := mustList(t, c, "Knowledge"); len(docs) != 0 {
		t.Fatalf("invalid at left %d Knowledge docs behind", len(docs))
	}
	if _, found, err := c.GetOne("Concept/at-invalid-mcp-know"); err != nil || found {
		t.Fatalf("invalid at left the about concept behind: found=%v err=%v", found, err)
	}
}

func TestMCPArtifactExplicitAtUpsert(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())
	locator := "arn:aws:ec2:us-east-1:123456789012:instance/i-mcp-at"

	// Create: explicit at is normalized and asserted.
	res := mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "at-v1",
		"at": mcpExplicitAtRaw,
	})
	var out mcpArtifactOut
	mcpDecode(t, res, &out)
	doc, found, err := c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("artifact missing after create: found=%v err=%v", found, err)
	}
	if got := str(doc, "at"); got != mcpExplicitAtWant {
		t.Fatalf("created Artifact.at = %q, want %q", got, mcpExplicitAtWant)
	}

	// Update without at: label changes, the stored timestamp is preserved.
	res = mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "at-v2",
	})
	mcpDecode(t, res, &out)
	doc, _, _ = c.GetOne(out.ID)
	if got := str(doc, "label"); got != "at-v2" {
		t.Fatalf("upsert did not update label: %q", got)
	}
	if got := str(doc, "at"); got != mcpExplicitAtWant {
		t.Fatalf("upsert without at rewrote Artifact.at = %q, want %q", got, mcpExplicitAtWant)
	}

	// Update with at: the explicit assertion replaces the stored timestamp.
	const replacementWant = "2020-01-02T01:04:05Z"
	res = mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "at-v3",
		"at": "2020-01-02T03:04:05+02:00",
	})
	mcpDecode(t, res, &out)
	doc, _, _ = c.GetOne(out.ID)
	if got := str(doc, "at"); got != replacementWant {
		t.Fatalf("explicit upsert Artifact.at = %q, want replacement %q", got, replacementWant)
	}
}

func TestMCPArtifactInvalidAtWritesNothing(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())
	locator := "arn:aws:ec2:us-east-1:123456789012:instance/i-mcp-at-invalid"
	const storedAt = "2020-01-02T03:04:05Z"

	res := mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "before",
		"at": storedAt,
	})
	var out mcpArtifactOut
	mcpDecode(t, res, &out)

	// Invalid create is rejected before a new Artifact is written.
	newLocator := locator + "-new"
	mcpExpectError(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": newLocator,
		"at": "2026-12-08T14:03:00,123Z",
	}, "invalid --at timestamp")
	if _, found, err := c.GetOne(ArtifactID(newLocator)); err != nil || found {
		t.Fatalf("invalid at created an artifact: found=%v err=%v", found, err)
	}

	// Offset normalization can carry a year-9999 instant into year 10000,
	// which RFC3339 cannot read back. It must be rejected here too, before
	// any write, exactly as the shared parseAt contract requires.
	yearLocator := locator + "-year-boundary"
	mcpExpectError(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": yearLocator,
		"at": "9999-12-31T23:59:59-01:00",
	}, "invalid --at timestamp")
	if _, found, err := c.GetOne(ArtifactID(yearLocator)); err != nil || found {
		t.Fatalf("year-boundary at created an artifact: found=%v err=%v", found, err)
	}

	// Invalid update is rejected before the existing document is replaced.
	mcpExpectError(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "after",
		"at": "2026-12-08T14:03:00+24:00",
	}, "invalid --at timestamp")
	doc, found, err := c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("existing artifact missing: found=%v err=%v", found, err)
	}
	if got := str(doc, "at"); got != storedAt {
		t.Fatalf("invalid at replaced Artifact.at = %q, want %q", got, storedAt)
	}
	if got := str(doc, "label"); got != "before" {
		t.Fatalf("invalid at updated label = %q, want before", got)
	}
}
