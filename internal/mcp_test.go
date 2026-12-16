package internal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newMCPSession wires an MCP client to the aglog server over the SDK's
// in-memory transport (the SDK's own client harness, per plan Task 19b
// step 2): server.Connect first, then client.Connect — the pattern from
// mcp/client_example_test.go.
func newMCPSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := NewMCPServer()
	clientSide, serverSide := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "aglog-mcp-test", Version: "v0.0.0"}, nil).
		Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// mcpCall invokes a tool and asserts the call succeeded at the protocol
// level (a tool-level error still returns a result; CallTool returns an
// error only for protocol-level failures).
func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	return res
}

// mcpDecode unmarshals the structured content of a successful tool result
// into the typed output struct (plan step 2: "structured hits decode").
func mcpDecode(t *testing.T, res *mcp.CallToolResult, dst any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", mcpResultText(t, res))
	}
	if res.StructuredContent == nil {
		t.Fatal("no structured content in result")
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
}

// mcpResultText concatenates the text content blocks of a result.
func mcpResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// mcpExpectError asserts the tool call fails as an MCP TOOL error (result
// with IsError, never a panic and never a protocol error) and that the
// message contains wantSub.
func mcpExpectError(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, wantSub string) {
	t.Helper()
	res := mcpCall(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s: expected tool error, got success: %+v", name, res.StructuredContent)
	}
	if text := mcpResultText(t, res); !strings.Contains(text, wantSub) {
		t.Fatalf("%s: error text %q does not contain %q", name, text, wantSub)
	}
}

// mcpStructuredMap returns a successful result's structured content as a
// JSON object. SDK v1.9 decodes it with UseNumber, so json.Number values
// (including integers above 2^53) are still exact here.
func mcpStructuredMap(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", mcpResultText(t, res))
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content = %T, want object", res.StructuredContent)
	}
	return m
}

// newFakeArtifactServer is a minimal in-memory document endpoint for the
// MCP in-memory tests: GET by ?id= returns the stored document array,
// POST appends, PUT replaces. It decodes and re-encodes with UseNumber,
// so arbitrary-precision sys:JSON numbers keep their exact lexemes.
func newFakeArtifactServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	docs := map[string]map[string]any{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encode := func(v any) {
			if err := json.NewEncoder(w).Encode(v); err != nil {
				t.Errorf("fake artifact server encode: %v", err)
			}
		}
		switch r.Method {
		case http.MethodGet:
			id := r.URL.Query().Get("id")
			mu.Lock()
			doc := docs[id]
			mu.Unlock()
			if doc == nil {
				encode([]map[string]any{})
				return
			}
			encode([]map[string]any{doc})
		case http.MethodPost:
			var in []map[string]any
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("fake artifact server read POST: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := readJSON(body, &in); err != nil {
				t.Errorf("fake artifact server decode POST: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ids := make([]string, 0, len(in))
			mu.Lock()
			for _, doc := range in {
				id := str(doc, "@id")
				docs[id] = doc
				ids = append(ids, "terminusdb:///data/"+id)
			}
			mu.Unlock()
			encode(ids)
		case http.MethodPut:
			var doc map[string]any
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("fake artifact server read PUT: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := readJSON(body, &doc); err != nil {
				t.Errorf("fake artifact server decode PUT: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			docs[str(doc, "@id")] = doc
			mu.Unlock()
			encode(map[string]any{"@type": "api:ReplaceDocumentResponse"})
		default:
			t.Errorf("fake artifact server: unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
}

func TestMCPToolsListed(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	want := []string{"aglog_actor_remint", "aglog_artifact", "aglog_harness_rm", "aglog_know", "aglog_link", "aglog_log", "aglog_query", "aglog_session", "aglog_usage"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestMCPQueryHits(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Query"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "implement", "--summary", "built the typed vector fallback wrappers"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"the vector index needs a term fallback", "--about", "terminusdb"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_query", map[string]any{"query": "vector fallback"})
	var out mcpQueryOut
	mcpDecode(t, res, &out)
	if len(out.Hits) < 2 {
		t.Fatalf("expected knowledge and activity hits, got %+v", out.Hits)
	}
	var knowledge, activity *mcpHit
	for i := range out.Hits {
		h := &out.Hits[i]
		switch {
		case strings.HasPrefix(h.ID, "Knowledge/"):
			knowledge = h
		case strings.HasPrefix(h.ID, "Activity/"):
			activity = h
		}
	}
	if knowledge == nil {
		t.Fatalf("no Knowledge hit in %+v", out.Hits)
	}
	if knowledge.Statement != "the vector index needs a term fallback" {
		t.Fatalf("knowledge statement = %q", knowledge.Statement)
	}
	if knowledge.At == "" {
		t.Fatal("knowledge hit has no at")
	}
	if len(knowledge.About) != 1 || knowledge.About[0] != "terminusdb" {
		t.Fatalf("knowledge about = %v, want [terminusdb] (concept labels)", knowledge.About)
	}
	if activity == nil {
		t.Fatalf("no Activity hit in %+v", out.Hits)
	}
	if activity.Kind != "implement" || activity.Summary != "built the typed vector fallback wrappers" {
		t.Fatalf("activity = %+v", activity)
	}
	if activity.At == "" {
		t.Fatal("activity hit has no at")
	}
}

func TestMCPQueryCountCapsEachKind(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Query Cap"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"capmote lesson one", "capmote lesson two"} {
		if err := CmdKnow([]string{s}); err != nil {
			t.Fatal(err)
		}
	}
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_query", map[string]any{"query": "capmote", "count": 1})
	var out mcpQueryOut
	mcpDecode(t, res, &out)
	n := 0
	for _, h := range out.Hits {
		if strings.HasPrefix(h.ID, "Knowledge/") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("count=1 must cap knowledge hits at 1, got %d (%+v)", n, out.Hits)
	}
}

func TestMCPQueryNoMatches(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_query", map[string]any{"query": "nothing matches this query"})
	var out mcpQueryOut
	mcpDecode(t, res, &out)
	if out.Hits == nil || len(out.Hits) != 0 {
		t.Fatalf("hits = %+v, want empty non-nil array", out.Hits)
	}
}

func TestMCPLogRoundTrip(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Log"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_log", map[string]any{
		"kind":      "implement",
		"summary":   "wrapped the log tool",
		"detail":    "inline detail payload",
		"mentions":  []string{"TerminusDB"},
		"artifacts": []string{"/tmp/aglog-mcp/feature.go"},
		"outcome":   "ok",
		"repo":      "aglog",
	})
	var out mcpLogOut
	mcpDecode(t, res, &out)
	if !strings.HasPrefix(out.ID, "Activity/") {
		t.Fatalf("id = %q, want Activity/ prefix", out.ID)
	}
	c := NewClient(LoadConfig())
	acts, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 {
		t.Fatalf("activities = %d, want 1", len(acts))
	}
	a := acts[0]
	if a.ID() != out.ID || a.Kind() != "implement" || a.Summary() != "wrapped the log tool" ||
		a.Detail() != "inline detail payload" || a.Outcome() != "ok" {
		t.Fatalf("activity round-trip mismatch: %+v", a.Raw())
	}
	if a.SessionID() == "" {
		t.Fatal("activity has no session (state-file binding)")
	}
	if len(a.Mentions()) != 1 || a.Mentions()[0] != "Concept/terminusdb" {
		t.Fatalf("mentions = %v", a.Mentions())
	}
	if len(a.Produced()) != 1 {
		t.Fatalf("produced = %v", a.Produced())
	}
	arts, err := c.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 1 || arts[0].RepositoryID() != "Repository/aglog" {
		t.Fatalf("artifact repo edge missing: %+v", arts)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state: found=%v err=%v", found, err)
	}
	if st.LastActivityID != out.ID {
		t.Fatalf("state last_activity_id = %q, want %q", st.LastActivityID, out.ID)
	}
}

func TestMCPLogCommitRoundTrip(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Commit"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_log", map[string]any{
		"kind":    "implement",
		"summary": "pinned a repo state",
		"commit":  "0198ab",
		"repo":    "aglog",
	})
	var out mcpLogOut
	mcpDecode(t, res, &out)
	c := NewClient(LoadConfig())
	arts, err := c.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 1 {
		t.Fatalf("artifacts = %d, want 1 (the commit artifact)", len(arts))
	}
	if arts[0].Commit() != "0198ab" || arts[0].RepositoryID() != "Repository/aglog" {
		t.Fatalf("commit artifact = %+v", arts[0].Raw())
	}
}

func TestMCPLogValidationErrors(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Log Errors"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	// invalid kind: rejected by the input schema's enum (decide|document|fix|implement|investigate|verify)
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "shipit", "summary": "bad kind"}, "shipit does not equal any of")
	// invalid outcome: rejected by the input schema's enum (ok|failed|blocked)
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "fix", "summary": "bad outcome", "outcome": "maybe"}, "maybe does not equal any of")
	// repo requires artifacts, locator or commit (the CLI's reconciled rule)
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "fix", "summary": "repo alone", "repo": "aglog"}, "repo requires artifacts, locator or commit")
	// commit cannot be combined with artifacts or locator (the CLI's reconciled rule)
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind": "fix", "summary": "both", "commit": "a1b2c3", "artifacts": []string{"/tmp/x"},
	}, "cannot be combined with artifacts")
	// no partial writes: every rule is checked before any DB call
	acts, err := NewClient(LoadConfig()).Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 0 {
		t.Fatalf("failed calls wrote %d activities", len(acts))
	}
}

func TestMCPLogNormalizesBlankLocators(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Blank Locators"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())

	// Blank-only artifacts are dropped, not minted as empty-locator
	// Artifacts (the pre-fix bug).
	res := mcpCall(t, cs, "aglog_log", map[string]any{
		"kind": "implement", "summary": "blanks only", "artifacts": []string{"", "   "},
	})
	var out mcpLogOut
	mcpDecode(t, res, &out)
	if len(out.Produced) != 0 {
		t.Fatalf("blank artifacts produced %v, want none", out.Produced)
	}
	arts, err := c.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 0 {
		t.Fatalf("blank artifacts must not mint Artifacts: %v", arts)
	}

	// Normalization happens BEFORE the repo guard, so blanks do not satisfy
	// "repo requires artifacts/locator or commit".
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind": "fix", "summary": "repo with blanks", "repo": "aglog",
		"artifacts": []string{"", "  "}, "locator": []string{" ", ""},
	}, "repo requires artifacts, locator or commit")

	// Non-blank entries are trimmed and written.
	res = mcpCall(t, cs, "aglog_log", map[string]any{
		"kind": "implement", "summary": "trimmed locator", "repo": "aglog",
		"artifacts": []string{"", "  s3://bucket/x  "},
	})
	mcpDecode(t, res, &out)
	wantID := ArtifactID("s3://bucket/x")
	if len(out.Produced) != 1 || out.Produced[0] != wantID {
		t.Fatalf("produced = %v, want [%s]", out.Produced, wantID)
	}
	doc, found, err := c.GetOne(wantID)
	if err != nil || !found {
		t.Fatalf("trimmed artifact missing: found=%v err=%v", found, err)
	}
	if str(doc, "locator") != "s3://bucket/x" {
		t.Fatalf("locator not trimmed: %q", str(doc, "locator"))
	}

	// A blank locator does not trip the commit-exclusivity guard, and no
	// empty-locator artifact is written.
	res = mcpCall(t, cs, "aglog_log", map[string]any{
		"kind": "verify", "summary": "commit with blank locator",
		"commit": "abc123", "locator": []string{""},
	})
	mcpDecode(t, res, &out)
	if len(out.Produced) != 1 || out.Produced[0] != ArtifactID("abc123") {
		t.Fatalf("commit-only produced = %v", out.Produced)
	}
	arts, err = c.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arts {
		if a.Locator() == "" {
			t.Fatalf("blank locator was minted: %v", a.Raw())
		}
	}

	// A real locator still conflicts with commit, and the error names the
	// locator input.
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind": "verify", "summary": "commit with real locator",
		"commit": "abc123", "locator": []string{"arn:aws:test:x"},
	}, "cannot be combined with artifacts or locator")
}

func TestMCPKnowRoundTrip(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Know"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "investigate", "--summary", "seed activity"}); err != nil {
		t.Fatal(err)
	}
	st, _, err := ReadState()
	if err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_know", map[string]any{
		"statement": "stdio servers exit cleanly on EOF",
		"about":     []string{"mcp"},
		"detail":    "the transport closes the session",
	})
	var out mcpKnowOut
	mcpDecode(t, res, &out)
	if !strings.HasPrefix(out.ID, "Knowledge/") {
		t.Fatalf("id = %q, want Knowledge/ prefix", out.ID)
	}
	ks, err := NewClient(LoadConfig()).KnowledgeDocs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ks) != 1 {
		t.Fatalf("knowledge docs = %d, want 1", len(ks))
	}
	k := ks[0]
	if k.ID() != out.ID || k.Statement() != "stdio servers exit cleanly on EOF" ||
		k.Detail() != "the transport closes the session" {
		t.Fatalf("knowledge round-trip mismatch: %+v", k.Raw())
	}
	if len(k.About()) != 1 || k.About()[0] != "Concept/mcp" {
		t.Fatalf("about = %v", k.About())
	}
	// same as the CLI: discovered_in attributes to the active session's last activity
	if k.DiscoveredIn() != st.LastActivityID {
		t.Fatalf("discovered_in = %q, want %q", k.DiscoveredIn(), st.LastActivityID)
	}
}

func TestMCPSessionChain(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	// start
	res := mcpCall(t, cs, "aglog_session", map[string]any{
		"action": "start", "actor": "hermes", "project": "MCP Chain", "summary": "chain via mcp",
	})
	var startOut mcpSessionOut
	mcpDecode(t, res, &startOut)
	if !strings.HasPrefix(startOut.ID, "Session/") {
		t.Fatalf("session id = %q", startOut.ID)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state: found=%v err=%v", found, err)
	}
	if st.SessionID != startOut.ID || st.Actor != "hermes" || st.ProjectID != "Project/mcp-chain" {
		t.Fatalf("state = %+v, want session %s", st, startOut.ID)
	}
	// log
	res = mcpCall(t, cs, "aglog_log", map[string]any{"kind": "verify", "summary": "chain log"})
	var logOut mcpLogOut
	mcpDecode(t, res, &logOut)
	// know
	res = mcpCall(t, cs, "aglog_know", map[string]any{"statement": "chain know"})
	var knowOut mcpKnowOut
	mcpDecode(t, res, &knowOut)
	ks, err := NewClient(LoadConfig()).KnowledgeDocs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ks) != 1 || ks[0].DiscoveredIn() != logOut.ID {
		t.Fatalf("chain know discovered_in = %+v", ks)
	}
	// end
	res = mcpCall(t, cs, "aglog_session", map[string]any{"action": "end"})
	var endOut mcpSessionOut
	mcpDecode(t, res, &endOut)
	if endOut.ID != startOut.ID {
		t.Fatalf("ended id = %q, want %q", endOut.ID, startOut.ID)
	}
	st, _, err = ReadState()
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ended {
		t.Fatal("state not marked ended")
	}
	sessions, err := NewClient(LoadConfig()).Sessions()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.ID() == startOut.ID && s.EndedAt() == "" {
			t.Fatal("ended_at not stamped")
		}
	}
	// a log after end must refuse through the MCP tool too (same as the CLI)
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "fix", "summary": "after end"}, "has ended")
}

func TestMCPSessionTelemetry(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Parent"}); err != nil {
		t.Fatal(err)
	}
	st, _, err := ReadState()
	if err != nil {
		t.Fatal(err)
	}
	parent := strings.TrimPrefix(st.SessionID, "Session/")
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_session", map[string]any{
		"action":         "start",
		"actor":          "hermes",
		"project":        "MCP Telemetry",
		"model":          "glm-5.3",
		"provider":       "litellm",
		"parent_session": parent, // bare id: same normalization as the CLI
		"repo":           "aglog",
		"repo_remote":    "https://example.com/aglog.git",
		"repo_path":      "/Volumes/Development/aglog",
	})
	var out mcpSessionOut
	mcpDecode(t, res, &out)
	sessions, err := NewClient(LoadConfig()).Sessions()
	if err != nil {
		t.Fatal(err)
	}
	var s *Session
	for i := range sessions {
		if sessions[i].ID() == out.ID {
			s = &sessions[i]
		}
	}
	if s == nil {
		t.Fatalf("session %s not in db", out.ID)
	}
	if s.Model() != "glm-5.3" || s.Provider() != "litellm" {
		t.Fatalf("telemetry = model %q provider %q", s.Model(), s.Provider())
	}
	if s.ParentID() != st.SessionID {
		t.Fatalf("parent = %q, want %q", s.ParentID(), st.SessionID)
	}
	if s.RepositoryID() != "Repository/aglog" {
		t.Fatalf("repository = %q", s.RepositoryID())
	}
	raw, found, err := NewClient(LoadConfig()).GetOne("Repository/aglog")
	if err != nil || !found {
		t.Fatalf("repository doc: found=%v err=%v", found, err)
	}
	repo := parseRepository(raw)
	if repo.Remote() != "https://example.com/aglog.git" || repo.Path() != "/Volumes/Development/aglog" {
		t.Fatalf("repository remote/path = %q / %q", repo.Remote(), repo.Path())
	}
}

func TestMCPSessionEndWithoutState(t *testing.T) {
	setupCmdDB(t) // chdirTemp: no .aglog-session.json exists
	cs := newMCPSession(t)
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "end"}, "no active session")
}

func TestMCPSessionStartRequiresActorAndProject(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	// The MCP tool surfaces the shared SessionStart domain message — the
	// same wording as the CLI (migration-008 parity), not a local variant.
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "start", "actor": "hermes"}, "session start requires --actor and --project")
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "start", "project": "No Actor"}, "session start requires --actor and --project")
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "rewind"}, "rewind does not equal any of")
}

func TestMCPLogKnowAfterCLISessionEnd(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "CLI Ended"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "fix", "summary": "after cli end"}, "has ended")
	mcpExpectError(t, cs, "aglog_know", map[string]any{"statement": "after cli end"}, "has ended")
}

// buildAglog builds the real CLI binary once per test for the subprocess
// stdio smoke test. The module root is resolved from this source file,
// not the cwd, because the test runs from a chdir'd temp dir.
func buildAglog(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Dir(filepath.Dir(thisFile)) // .../aglog/internal/x_test.go → .../aglog
	bin := filepath.Join(t.TempDir(), "aglog")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func TestMCPStdioSmoke(t *testing.T) {
	setupCmdDB(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bin := buildAglog(t)

	// EOF on stdin (a harness that exits without saying goodbye) must end
	// the server cleanly: exit code 0, no hang.
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	eofCmd := exec.Command(bin, "mcp")
	eofCmd.Dir = cwd
	eofCmd.Stdin = devnull
	if err := eofCmd.Run(); err != nil {
		t.Fatalf("aglog mcp with EOF stdin must exit cleanly: %v", err)
	}

	// End-to-end over real stdio: spawn `aglog mcp` via the SDK's
	// CommandTransport and run session start → log → query round-trips
	// against the isolated DB, in the temp cwd (state-file binding).
	ctx := context.Background()
	cmd := exec.Command(bin, "mcp")
	cmd.Dir = cwd
	transport := &mcp.CommandTransport{Command: cmd}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "aglog-smoke", Version: "v0.0.0"}, nil).
		Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("stdio connect: %v", err)
	}
	listRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != 9 {
		t.Fatalf("stdio tool list = %d tools, want 9", len(listRes.Tools))
	}

	res := mcpCall(t, cs, "aglog_session", map[string]any{
		"action": "start", "actor": "hermes", "project": "Stdio Smoke",
	})
	var startOut mcpSessionOut
	mcpDecode(t, res, &startOut)

	res = mcpCall(t, cs, "aglog_log", map[string]any{"kind": "implement", "summary": "stdio round trip"})
	var logOut mcpLogOut
	mcpDecode(t, res, &logOut)
	if !strings.HasPrefix(logOut.ID, "Activity/") {
		t.Fatalf("stdio log id = %q", logOut.ID)
	}

	res = mcpCall(t, cs, "aglog_query", map[string]any{"query": "stdio round trip"})
	var q mcpQueryOut
	mcpDecode(t, res, &q)
	foundHit := false
	for _, h := range q.Hits {
		if h.ID == logOut.ID {
			foundHit = true
		}
	}
	if !foundHit {
		t.Fatalf("stdio query did not return the logged activity: %+v", q.Hits)
	}

	// Close = close stdin → the server exits on its own (CommandTransport
	// Close waits for the process; a hang would fail the test).
	if err := cs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestMCPActorFields pins the Task 18g actor surface of the MCP tools:
// aglog_session start takes actor + actor_type (enum-validated, default agent)
// and aglog_log takes actors entries — name resolves only pre-existing
// actors, name:type creates with explicit provenance, absent resolves to
// [session.actor] at write time (the CLI --actor semantics, verbatim).
func TestMCPActorFields(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)

	// session start via MCP with a human actor_type
	res := mcpCall(t, cs, "aglog_session", map[string]any{
		"action": "start", "actor": "hermes", "actor_type": "human", "project": "MCP Actors",
	})
	var startOut mcpSessionOut
	mcpDecode(t, res, &startOut)
	c := NewClient(LoadConfig())
	hermes, found, err := c.GetOne("Actor/hermes")
	if err != nil || !found {
		t.Fatalf("Actor/hermes missing: %v %v", found, err)
	}
	if str(hermes, "actor_type") != "human" {
		t.Fatalf("actor_type must land on the actor doc: %v", hermes)
	}

	// default actors: log without the field resolves [session.actor]
	res = mcpCall(t, cs, "aglog_log", map[string]any{"kind": "implement", "summary": "default actor"})
	var logOut mcpLogOut
	mcpDecode(t, res, &logOut)
	doc, _, _ := c.GetOne(logOut.ID)
	if got := idList(doc, "actors"); len(got) != 1 || got[0] != "Actor/hermes" {
		t.Fatalf("default actors = %v, want [Actor/hermes]", got)
	}

	// name:type creates a new actor; the activity carries the deviation set
	res = mcpCall(t, cs, "aglog_log", map[string]any{"kind": "decide", "summary": "pair decision",
		"actors": []string{"jamie:human"}})
	mcpDecode(t, res, &logOut)
	doc, _, _ = c.GetOne(logOut.ID)
	if got := idList(doc, "actors"); len(got) != 1 || got[0] != "Actor/jamie" {
		t.Fatalf("deviating actors = %v, want [Actor/jamie]", got)
	}
	jamie, found, _ := c.GetOne("Actor/jamie")
	if !found || str(jamie, "actor_type") != "human" {
		t.Fatalf("jamie must exist with explicit human provenance: %v", jamie)
	}

	// bare name resolves only a pre-existing actor — unknown is an error
	mcpExpectError(t, cs, "aglog_log", map[string]any{"kind": "verify", "summary": "ghost",
		"actors": []string{"ghost"}}, "a new actor requires a type segment")

	// invalid actor_type is rejected by the enum schema before the handler
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "start",
		"actor": "bogus", "actor_type": "robot", "project": "Nope"}, "does not equal any of")
}

// --- migration-007 MCP parity ---------------------------------------------

// mcpToolSchema returns one tool's client-side input schema as a generic
// JSON object (the SDK serializes the server schema into a map).
func mcpToolSchema(t *testing.T, cs *mcp.ClientSession, name string) (map[string]any, string) {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name != name {
			continue
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s input schema is not a JSON object: %v", name, err)
		}
		return schema, tool.Description
	}
	t.Fatalf("tool %s not listed", name)
	return nil, ""
}

func mcpSchemaProps(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema has no properties object: %v", schema)
	}
	return props
}

func mcpSchemaRequired(t *testing.T, schema map[string]any) []string {
	t.Helper()
	raw, _ := schema["required"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestMCPArtifactSchemaAllowsArbitraryJSON is the DB-free schema-dump
// gate: aglog_artifact.properties accepts any JSON value, while the
// top-level input remains additionalProperties:false.
func TestMCPArtifactSchemaAllowsArbitraryJSON(t *testing.T) {
	cs := newMCPSession(t)
	schema, _ := mcpToolSchema(t, cs, "aglog_artifact")
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("aglog_artifact input schema = %v", schema)
	}
	propSchema, ok := props["properties"].(map[string]any)
	if !ok {
		t.Fatalf("aglog_artifact properties schema = %T %v", props["properties"], props["properties"])
	}
	if typ, hasType := propSchema["type"]; hasType {
		t.Fatalf("properties must accept any JSON value, schema restricts type to %v", typ)
	}
	if ap, hasAP := propSchema["additionalProperties"]; hasAP {
		t.Fatalf("properties must accept any JSON value, schema carries additionalProperties %v", ap)
	}
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("aglog_artifact top-level schema must keep additionalProperties:false, got %v", schema["additionalProperties"])
	}
}

func TestMCPLinkDescriptionOrdinals(t *testing.T) {
	cs := newMCPSession(t)
	_, desc := mcpToolSchema(t, cs, "aglog_link")
	if !strings.Contains(desc, "16 curatable rels") ||
		!strings.Contains(desc, "operated_by (the 16th)") ||
		!strings.Contains(desc, "references is the 17th") {
		t.Fatalf("aglog_link description must pin 16 curatable rels, operated_by=16th, references=17th: %q", desc)
	}
	if strings.Contains(desc, "17th, operated_by") {
		t.Fatalf("aglog_link description must not call operated_by the 17th: %q", desc)
	}
}

// TestMCPToolSchemasMigration007 is the schema-dump gate: every new
// migration-007 parameter must be declared (the structs are
// additionalProperties:false), and the link predicate enum must be the
// CLI's full curatable whitelist.
func TestMCPToolSchemasMigration007(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)

	for _, name := range []string{"aglog_query", "aglog_log", "aglog_know", "aglog_artifact", "aglog_link", "aglog_session"} {
		schema, _ := mcpToolSchema(t, cs, name)
		if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
			t.Errorf("%s input schema must set additionalProperties:false, got %v", name, schema["additionalProperties"])
		}
	}

	artifactSchema, artifactDesc := mcpToolSchema(t, cs, "aglog_artifact")
	artProps := mcpSchemaProps(t, artifactSchema)
	for _, p := range []string{"kind", "locator", "label", "properties", "at"} {
		if _, ok := artProps[p]; !ok {
			t.Errorf("aglog_artifact schema missing %q: %v", p, artProps)
		}
	}
	// properties must accept ANY JSON value: sys:JSON is not object-only.
	// An unrestricted schema is `{}` (no type/additionalProperties), while
	// the top-level tool schema stays additionalProperties:false.
	propSchema, ok := artProps["properties"].(map[string]any)
	if !ok {
		t.Fatalf("aglog_artifact properties schema = %T %v", artProps["properties"], artProps["properties"])
	}
	if typ, hasType := propSchema["type"]; hasType {
		t.Errorf("aglog_artifact properties must not be restricted to type %v (arrays/scalars/null are legal sys:JSON)", typ)
	}
	if ap, hasAP := propSchema["additionalProperties"]; hasAP {
		t.Errorf("aglog_artifact properties must not carry an object-only additionalProperties schema: %v", ap)
	}
	if _, ok := artProps["at"]; !ok {
		t.Error("aglog_artifact must expose the optional explicit timestamp parameter")
	}
	required := mcpSchemaRequired(t, artifactSchema)
	sort.Strings(required)
	if strings.Join(required, ",") != "kind,locator" {
		t.Errorf("aglog_artifact required = %v, want [kind locator]", required)
	}
	if !strings.Contains(artifactDesc, "RFC3339") ||
		!strings.Contains(artifactDesc, "at") ||
		!strings.Contains(artifactDesc, "link-derived") {
		t.Errorf("aglog_artifact description must explain explicit-at and migration-007 semantics: %q", artifactDesc)
	}

	logSchema, logDesc := mcpToolSchema(t, cs, "aglog_log")
	logProps := mcpSchemaProps(t, logSchema)
	for _, p := range []string{"references", "locator", "artifacts", "at"} {
		if _, ok := logProps[p]; !ok {
			t.Errorf("aglog_log schema missing %q: %v", p, logProps)
		}
	}
	artDesc, _ := logProps["artifacts"].(map[string]any)
	if d, _ := artDesc["description"].(string); !strings.Contains(d, "path/ARN/URI") {
		t.Errorf("aglog_log artifacts description must be the generic locator: %q", d)
	}
	if !strings.Contains(logDesc, "references") || !strings.Contains(logDesc, "link-derived") ||
		!strings.Contains(logDesc, "RFC3339") {
		t.Errorf("aglog_log description must explain references, link-derived visibility and explicit at: %q", logDesc)
	}

	knowSchema, knowDesc := mcpToolSchema(t, cs, "aglog_know")
	if _, ok := mcpSchemaProps(t, knowSchema)["references"]; !ok {
		t.Errorf("aglog_know schema missing references: %v", mcpSchemaProps(t, knowSchema))
	}
	if _, ok := mcpSchemaProps(t, knowSchema)["at"]; !ok {
		t.Errorf("aglog_know schema missing at: %v", mcpSchemaProps(t, knowSchema))
	}
	if !strings.Contains(knowDesc, "references") || !strings.Contains(knowDesc, "link-derived") ||
		!strings.Contains(knowDesc, "RFC3339") {
		t.Errorf("aglog_know description must explain references, link-derived visibility and explicit at: %q", knowDesc)
	}

	linkSchema, linkDesc := mcpToolSchema(t, cs, "aglog_link")
	linkProps := mcpSchemaProps(t, linkSchema)
	for _, p := range []string{"subject", "predicate", "object"} {
		if _, ok := linkProps[p]; !ok {
			t.Errorf("aglog_link schema missing %q: %v", p, linkProps)
		}
	}
	predSchema, _ := linkProps["predicate"].(map[string]any)
	enumRaw, _ := predSchema["enum"].([]any)
	var gotPreds []string
	for _, v := range enumRaw {
		if s, ok := v.(string); ok {
			gotPreds = append(gotPreds, s)
		}
	}
	if strings.Join(gotPreds, ",") != strings.Join(predicateList(), ",") {
		t.Errorf("aglog_link predicate enum = %v, want the CLI whitelist %v", gotPreds, predicateList())
	}
	for _, want := range []string{"references", "part_of"} {
		if !strings.Contains(linkDesc, want) {
			t.Errorf("aglog_link description must mention %q: %q", want, linkDesc)
		}
	}
	if !strings.Contains(linkDesc, "21 link.rel") || !strings.Contains(linkDesc, "link-derived") {
		t.Errorf("aglog_link description must explain the 21-rel graph vocabulary and link-derived visibility: %q", linkDesc)
	}
	// Ordinal regression gate: references is the 17th graph rel;
	// operated_by is the 16th and structural (not curatable). The old
	// description wrongly called operated_by the 17th.
	if !strings.Contains(linkDesc, "references is the 17th") {
		t.Errorf("aglog_link description must name references as the 17th graph rel: %q", linkDesc)
	}
	if !strings.Contains(linkDesc, "operated_by (the 16th)") {
		t.Errorf("aglog_link description must name operated_by as the 16th/structural rel: %q", linkDesc)
	}
	if strings.Contains(linkDesc, "17th, operated_by") {
		t.Errorf("aglog_link description must not call operated_by the 17th: %q", linkDesc)
	}
	if _, sessionDesc := mcpToolSchema(t, cs, "aglog_session"); !strings.Contains(sessionDesc, "link-derived") {
		t.Errorf("aglog_session description must explain link-derived artifact visibility: %q", sessionDesc)
	}
	if _, queryDesc := mcpToolSchema(t, cs, "aglog_query"); !strings.Contains(queryDesc, "references") {
		t.Errorf("aglog_query description must mention migration-007 references: %q", queryDesc)
	}
}

func TestMCPArtifactUpsertRoundTrip(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())
	locator := "arn:aws:ec2:us-east-1:123456789012:instance/i-mcp"

	res := mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind":    "aws:ec2:instance",
		"locator": locator,
		"label":   "web-2",
		"properties": map[string]any{
			"region": "us-east-1",
			"nested": map[string]any{"n": 1},
		},
	})
	var out mcpArtifactOut
	mcpDecode(t, res, &out)
	if out.ID != ArtifactID(locator) {
		t.Fatalf("artifact id = %q, want locator-derived %q", out.ID, ArtifactID(locator))
	}
	if out.Kind != "aws:ec2:instance" || out.Label != "web-2" || out.Locator != locator {
		t.Fatalf("artifact output envelope = %+v", out)
	}
	if outProps, ok := out.Properties.(map[string]any); !ok || outProps["region"] != "us-east-1" {
		t.Fatalf("artifact output properties = %T %v", out.Properties, out.Properties)
	}
	doc, found, err := c.GetOne(out.ID)
	if err != nil || !found {
		t.Fatalf("artifact missing: found=%v err=%v", found, err)
	}
	if str(doc, "kind") != "aws:ec2:instance" || str(doc, "label") != "web-2" {
		t.Fatalf("artifact envelope = %v", doc)
	}
	props, ok := doc["properties"].(map[string]any)
	if !ok || props["region"] != "us-east-1" {
		t.Fatalf("properties did not round-trip: %T %v", doc["properties"], doc["properties"])
	}
	if nested, ok := props["nested"].(map[string]any); !ok || nested["n"] != json.Number("1") {
		t.Fatalf("nested properties did not round-trip: %v", props)
	}
	// No synthetic activity and no project/session edge.
	acts, err := c.List("Activity")
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 0 {
		t.Fatalf("aglog_artifact must not invent activities: %v", acts)
	}

	// Upsert by locator: label updates, omitted properties are preserved.
	res = mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "aws:ec2:instance", "locator": locator, "label": "web-3",
	})
	mcpDecode(t, res, &out)
	doc, _, _ = c.GetOne(out.ID)
	if str(doc, "label") != "web-3" {
		t.Fatalf("upsert did not update label: %v", doc)
	}
	if _, ok := doc["properties"].(map[string]any); !ok {
		t.Fatalf("upsert without properties must preserve stored properties: %v", doc)
	}

	// Required inputs are schema-enforced.
	for _, args := range []map[string]any{
		{"locator": locator},
		{"kind": "aws:ec2:instance"},
		{"kind": "", "locator": locator},
	} {
		res := mcpCall(t, cs, "aglog_artifact", args)
		if !res.IsError {
			t.Fatalf("aglog_artifact with %v must be rejected", args)
		}
	}
}

func TestMCPArtifactPropertiesArbitraryJSON(t *testing.T) {
	ts := newFakeArtifactServer(t)
	defer ts.Close()
	t.Setenv("AGLOG_URL", ts.URL)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())

	cases := []struct {
		name  string
		value any
	}{
		{"object", map[string]any{"region": "us-east-1", "n": json.Number("1")}},
		{"array", []any{"x", json.Number("2")}},
		{"string", "hello"},
		{"number", json.Number("42")},
		{"bool", true},
		{"null", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			locator := "arn:aws:test:props/" + tc.name
			res := mcpCall(t, cs, "aglog_artifact", map[string]any{
				"kind": "test:thing", "locator": locator, "properties": tc.value,
			})
			structured := mcpStructuredMap(t, res)
			got, present := structured["properties"]
			if !present {
				t.Fatalf("properties key absent from structured output: %v", structured)
			}
			doc, found, err := c.GetOne(ArtifactID(locator))
			if err != nil || !found {
				t.Fatalf("stored artifact missing: found=%v err=%v", found, err)
			}
			stored, present := doc["properties"]
			if !present {
				t.Fatalf("properties key absent from stored document: %v", doc)
			}
			switch tc.name {
			case "object":
				m, ok := got.(map[string]any)
				if !ok || m["region"] != "us-east-1" || m["n"] != json.Number("1") {
					t.Fatalf("object properties = %#v", got)
				}
				sm := stored.(map[string]any)
				if sm["n"] != json.Number("1") {
					t.Fatalf("stored object number = %#v (%T)", sm["n"], sm["n"])
				}
			case "array":
				a, ok := got.([]any)
				if !ok || len(a) != 2 || a[0] != "x" || a[1] != json.Number("2") {
					t.Fatalf("array properties = %#v", got)
				}
				sa := stored.([]any)
				if sa[1] != json.Number("2") {
					t.Fatalf("stored array number = %#v (%T)", sa[1], sa[1])
				}
			case "string":
				if got != "hello" || stored != "hello" {
					t.Fatalf("string properties = %#v / stored %#v", got, stored)
				}
			case "number":
				if got != json.Number("42") || stored != json.Number("42") {
					t.Fatalf("scalar number = %#v (%T) / stored %#v (%T)", got, got, stored, stored)
				}
			case "bool":
				if got != true || stored != true {
					t.Fatalf("bool properties = %#v / stored %#v", got, stored)
				}
			case "null":
				if got != nil || stored != nil {
					t.Fatalf("null properties = %#v / stored %#v (key must be present with null)", got, stored)
				}
			}
		})
	}
}

// TestMCPArtifactPropertiesLargeInteger pins the >2^53 path end to end:
// the MCP input arrives as arbitrary JSON, is stored exactly, survives a
// label-only upsert, and comes back exact in structured output.
func TestMCPArtifactPropertiesLargeInteger(t *testing.T) {
	ts := newFakeArtifactServer(t)
	defer ts.Close()
	t.Setenv("AGLOG_URL", ts.URL)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())
	locator := "arn:aws:test:props/big"

	res := mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "test:thing", "locator": locator, "label": "big-1",
		"properties": map[string]any{
			"big":    json.Number(bigJSON),
			"nested": []any{json.Number("9007199254740995")},
		},
	})
	structured := mcpStructuredMap(t, res)
	props, ok := structured["properties"].(map[string]any)
	if !ok || props["big"] != json.Number(bigJSON) {
		t.Fatalf("structured big integer = %#v", structured["properties"])
	}
	if props["nested"].([]any)[0] != json.Number("9007199254740995") {
		t.Fatalf("structured nested big integer = %#v", props["nested"])
	}

	id := ArtifactID(locator)
	assertStored := func(label string) {
		t.Helper()
		doc, found, err := c.GetOne(id)
		if err != nil || !found {
			t.Fatalf("%s: artifact missing found=%v err=%v", label, found, err)
		}
		stored := doc["properties"].(map[string]any)
		if stored["big"] != json.Number(bigJSON) {
			t.Fatalf("%s: stored big = %#v (%T)", label, stored["big"], stored["big"])
		}
		if stored["nested"].([]any)[0] != json.Number("9007199254740995") {
			t.Fatalf("%s: stored nested = %#v", label, stored["nested"])
		}
	}
	assertStored("after add")

	// Label-only upsert (properties omitted): read-modify-write must keep
	// every digit of the stored arbitrary-precision numbers.
	res = mcpCall(t, cs, "aglog_artifact", map[string]any{
		"kind": "test:thing", "locator": locator, "label": "big-2",
	})
	structured = mcpStructuredMap(t, res)
	props, ok = structured["properties"].(map[string]any)
	if !ok || props["big"] != json.Number(bigJSON) {
		t.Fatalf("label-only upsert rounded properties: %#v", structured["properties"])
	}
	assertStored("after label-only upsert")
}

func TestMCPArtifactReadBackFailureIsToolError(t *testing.T) {
	newServer := func(t *testing.T, secondGetStatus int, secondGetBody string) *httptest.Server {
		t.Helper()
		var getCount int
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				getCount++
				if getCount == 1 {
					_, _ = io.WriteString(w, `[]`)
					return
				}
				w.WriteHeader(secondGetStatus)
				_, _ = io.WriteString(w, secondGetBody)
			case http.MethodPost:
				_, _ = io.WriteString(w, `["terminusdb:///data/Artifact/readback"]`)
			default:
				t.Errorf("unexpected method %s", r.Method)
			}
		}))
	}

	t.Run("read error", func(t *testing.T) {
		ts := newServer(t, http.StatusInternalServerError, `{"error":"boom"}`)
		defer ts.Close()
		t.Setenv("AGLOG_URL", ts.URL)
		_, _, err := mcpArtifactTool(context.Background(), nil, mcpArtifactIn{Kind: "test:thing", Locator: "readback"})
		if err == nil || !strings.Contains(err.Error(), "read-back failed") {
			t.Fatalf("read-back error must be propagated as a tool error, got %v", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		ts := newServer(t, http.StatusOK, `[]`)
		defer ts.Close()
		t.Setenv("AGLOG_URL", ts.URL)
		_, _, err := mcpArtifactTool(context.Background(), nil, mcpArtifactIn{Kind: "test:thing", Locator: "readback"})
		if err == nil || !strings.Contains(err.Error(), "missing on read-back") {
			t.Fatalf("missing read-back must be a tool error, got %v", err)
		}
	})
}

func TestMCPLogReferencesAndLocator(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Refs"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())

	refLoc := "arn:aws:ec2:us-east-1:123:instance/i-ref"
	res := mcpCall(t, cs, "aglog_artifact", map[string]any{"kind": "aws:ec2:instance", "locator": refLoc})
	var artOut mcpArtifactOut
	mcpDecode(t, res, &artOut)

	producedLoc := "arn:aws:ec2:us-east-1:123:volume/vol-produced"
	res = mcpCall(t, cs, "aglog_log", map[string]any{
		"kind":       "implement",
		"summary":    "wired the external object",
		"references": []string{artOut.ID},
		"locator":    []string{producedLoc},
		"repo":       "aglog",
	})
	var logOut mcpLogOut
	mcpDecode(t, res, &logOut)
	if len(logOut.References) != 1 || logOut.References[0] != artOut.ID {
		t.Fatalf("log output references = %v, want [%s]", logOut.References, artOut.ID)
	}
	if len(logOut.Produced) != 1 || logOut.Produced[0] != ArtifactID(producedLoc) {
		t.Fatalf("log output produced = %v, want [%s]", logOut.Produced, ArtifactID(producedLoc))
	}
	doc, found, err := c.GetOne(logOut.ID)
	if err != nil || !found {
		t.Fatalf("activity missing: found=%v err=%v", found, err)
	}
	if got := idList(doc, "references"); len(got) != 1 || got[0] != artOut.ID {
		t.Fatalf("Activity.references = %v, want [%s]", got, artOut.ID)
	}
	producedID := ArtifactID(producedLoc)
	if got := idList(doc, "produced"); len(got) != 1 || got[0] != producedID {
		t.Fatalf("Activity.produced = %v, want [%s]", got, producedID)
	}
	art, found, err := c.GetOne(producedID)
	if err != nil || !found {
		t.Fatalf("locator artifact missing: found=%v err=%v", found, err)
	}
	if str(art, "locator") != producedLoc || str(art, "repository") != "Repository/aglog" {
		t.Fatalf("locator artifact = %v", art)
	}

	// Invalid references fail before any write.
	before := len(mustList(t, c, "Activity"))
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind": "investigate", "summary": "bad refs",
		"references": []string{"Artifact/does-not-exist"},
	}, "not found")
	if after := len(mustList(t, c, "Activity")); after != before {
		t.Fatalf("failed reference validation wrote an activity: before=%d after=%d", before, after)
	}
	if _, err := c.Post([]map[string]any{{
		"@type": "Concept", "@id": "Concept/not-an-artifact", "label": "not an artifact",
	}}, "tester", "seed concept", false); err != nil {
		t.Fatal(err)
	}
	mcpExpectError(t, cs, "aglog_log", map[string]any{
		"kind": "investigate", "summary": "bad refs",
		"references": []string{"Concept/not-an-artifact"},
	}, "not an Artifact")
}

func TestMCPKnowReferences(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "MCP Know Refs"}); err != nil {
		t.Fatal(err)
	}
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())

	loc := "arn:aws:iam::123:role/app"
	res := mcpCall(t, cs, "aglog_artifact", map[string]any{"kind": "aws:iam:role", "locator": loc})
	var artOut mcpArtifactOut
	mcpDecode(t, res, &artOut)

	res = mcpCall(t, cs, "aglog_know", map[string]any{
		"statement":  "the app role is the confused-deputy boundary",
		"references": []string{artOut.ID},
		"about":      []string{"iam"},
	})
	var knowOut mcpKnowOut
	mcpDecode(t, res, &knowOut)
	if len(knowOut.References) != 1 || knowOut.References[0] != artOut.ID {
		t.Fatalf("know output references = %v, want [%s]", knowOut.References, artOut.ID)
	}
	doc, found, err := c.GetOne(knowOut.ID)
	if err != nil || !found {
		t.Fatalf("knowledge missing: found=%v err=%v", found, err)
	}
	if got := idList(doc, "references"); len(got) != 1 || got[0] != artOut.ID {
		t.Fatalf("Knowledge.references = %v, want [%s]", got, artOut.ID)
	}

	before := len(mustList(t, c, "Knowledge"))
	mcpExpectError(t, cs, "aglog_know", map[string]any{
		"statement": "bad refs", "references": []string{"Artifact/does-not-exist"},
	}, "not found")
	if after := len(mustList(t, c, "Knowledge")); after != before {
		t.Fatalf("failed reference validation wrote knowledge: before=%d after=%d", before, after)
	}
}

func TestMCPLinkRoundTrip(t *testing.T) {
	setupCmdDB(t)
	cs := newMCPSession(t)
	c := NewClient(LoadConfig())

	mkArtifact := func(locator, kind string) string {
		t.Helper()
		res := mcpCall(t, cs, "aglog_artifact", map[string]any{"kind": kind, "locator": locator})
		var out mcpArtifactOut
		mcpDecode(t, res, &out)
		return out.ID
	}
	instanceID := mkArtifact("arn:aws:ec2:us-east-1:123:instance/i-link", "aws:ec2:instance")
	roleID := mkArtifact("arn:aws:iam::123:role/app", "aws:iam:role")

	// Artifact.references (Set) — the new migration-007 edge.
	res := mcpCall(t, cs, "aglog_link", map[string]any{
		"subject": instanceID, "predicate": "references", "object": roleID,
	})
	var linkOut mcpLinkOut
	mcpDecode(t, res, &linkOut)
	if linkOut.Result != "linked" {
		t.Fatalf("link result = %q, want linked", linkOut.Result)
	}
	doc, _, _ := c.GetOne(instanceID)
	if got := idList(doc, "references"); len(got) != 1 || got[0] != roleID {
		t.Fatalf("Artifact.references = %v, want [%s]", got, roleID)
	}
	// Idempotent Set add.
	res = mcpCall(t, cs, "aglog_link", map[string]any{
		"subject": instanceID, "predicate": "references", "object": roleID,
	})
	mcpDecode(t, res, &linkOut)
	if linkOut.Result != "already_linked" {
		t.Fatalf("repeat link result = %q, want already_linked", linkOut.Result)
	}
	// Artifact.part_of (single) — the other migration-007 edge.
	res = mcpCall(t, cs, "aglog_link", map[string]any{
		"subject": instanceID, "predicate": "part_of", "object": roleID,
	})
	mcpDecode(t, res, &linkOut)
	doc, _, _ = c.GetOne(instanceID)
	if str(doc, "part_of") != roleID {
		t.Fatalf("Artifact.part_of = %v, want %s", doc["part_of"], roleID)
	}

	// Knowledge.references — the third migration-007 edge.
	res = mcpCall(t, cs, "aglog_know", map[string]any{"statement": "the instance assumes the app role"})
	var knowOut mcpKnowOut
	mcpDecode(t, res, &knowOut)
	res = mcpCall(t, cs, "aglog_link", map[string]any{
		"subject": knowOut.ID, "predicate": "references", "object": roleID,
	})
	mcpDecode(t, res, &linkOut)
	kdoc, _, _ := c.GetOne(knowOut.ID)
	if got := idList(kdoc, "references"); len(got) != 1 || got[0] != roleID {
		t.Fatalf("Knowledge.references = %v, want [%s]", got, roleID)
	}

	// Invalid predicate (enum-rejected) and missing endpoints.
	mcpExpectError(t, cs, "aglog_link", map[string]any{
		"subject": instanceID, "predicate": "hates", "object": roleID,
	}, "hates")
	mcpExpectError(t, cs, "aglog_link", map[string]any{
		"subject": "Artifact/missing", "predicate": "references", "object": roleID,
	}, "not found")
}

// mustList is a tiny List helper for the no-partial-write assertions.
func mustList(t *testing.T, c *Client, typ string) []map[string]any {
	t.Helper()
	docs, err := c.List(typ)
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// --- migration-008 MCP parity ---------------------------------------------

// mcpUsageCount is the no-partial-write counter for the 008 node classes.
func mcpUsageCount(t *testing.T, c *Client, typ string) int {
	t.Helper()
	docs, err := c.List(typ)
	if err != nil {
		t.Fatalf("List(%s): %v", typ, err)
	}
	return len(docs)
}

// TestMCPUsageSchema is the schema-dump gate for aglog_usage (M008-AC-7):
// every domain param is declared, provider/model are required, the schema
// stays additionalProperties:false, reasoning_level is a plain string
// (NOT an enum) and telemetry accepts any JSON value.
func TestMCPUsageSchema(t *testing.T) {
	cs := newMCPSession(t)
	schema, desc := mcpToolSchema(t, cs, "aglog_usage")
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("aglog_usage top-level schema must keep additionalProperties:false, got %v", schema["additionalProperties"])
	}
	props := mcpSchemaProps(t, schema)
	for _, p := range []string{"provider", "model", "session", "activity",
		"reasoning_level", "at", "provider_endpoint", "provider_kind", "telemetry"} {
		if _, ok := props[p]; !ok {
			t.Errorf("aglog_usage schema missing %q: %v", p, props)
		}
	}
	required := mcpSchemaRequired(t, schema)
	sort.Strings(required)
	if strings.Join(required, ",") != "model,provider" {
		t.Errorf("aglog_usage required = %v, want [model provider]", required)
	}
	// reasoning_level is a provider-specific free string: plain "string",
	// never a JSON-Schema enum.
	rl, ok := props["reasoning_level"].(map[string]any)
	if !ok {
		t.Fatalf("reasoning_level schema = %T %v", props["reasoning_level"], props["reasoning_level"])
	}
	if _, hasEnum := rl["enum"]; hasEnum {
		t.Errorf("reasoning_level must NOT be an enum: %v", rl)
	}
	if typ, hasType := rl["type"]; !hasType || typ != "string" {
		t.Errorf("reasoning_level must be a plain string, got type %v", typ)
	}
	// telemetry mirrors aglog_artifact.properties: arbitrary JSON.
	tel, ok := props["telemetry"].(map[string]any)
	if !ok {
		t.Fatalf("telemetry schema = %T %v", props["telemetry"], props["telemetry"])
	}
	if typ, hasType := tel["type"]; hasType {
		t.Errorf("telemetry must accept any JSON value, schema restricts type to %v", typ)
	}
	if ap, hasAP := tel["additionalProperties"]; hasAP {
		t.Errorf("telemetry must not carry an object-only additionalProperties schema: %v", ap)
	}
	// The description must explain the 008 contract (spec §3.2 MCP parity).
	for _, want := range []string{"per-use", "Session.model", "session", "RFC3339"} {
		if !strings.Contains(desc, want) {
			t.Errorf("aglog_usage description must mention %q: %q", want, desc)
		}
	}
}

// TestMCPUsageRoundTrip is the live in-memory gate for the happy path:
// one call upserts Provider/Model and appends exactly one ModelUsage in
// one transaction, never touching the legacy Session strings; an
// identical second call is a second use with a distinct runtime id.
func TestMCPUsageRoundTrip(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage",
		"--model", "LegacyM", "--provider", "LegacyP")
	before := len(commitLog(t, c))
	cs := newMCPSession(t)

	args := map[string]any{
		"provider":          "NewP",
		"model":             "NewM",
		"session":           st.SessionID,
		"reasoning_level":   " x ",
		"at":                "2026-12-01T10:00:00+02:00",
		"provider_endpoint": "  https://api.newp.example.com/v1  ",
		"provider_kind":     "cloud",
		"telemetry":         map[string]any{"big": json.Number(bigJSON), "nested": []any{json.Number("9007199254740995"), nil}},
	}
	res := mcpCall(t, cs, "aglog_usage", args)
	structured := mcpStructuredMap(t, res)
	if structured["usage"] == "" || structured["model"] != "Model/newp/newm" ||
		structured["provider"] != "Provider/newp" || structured["session"] != st.SessionID {
		t.Fatalf("usage resolution output wrong: %v", structured)
	}
	usageID, _ := structured["usage"].(string)
	if !strings.HasPrefix(usageID, "ModelUsage/") {
		t.Fatalf("usage id must be server-minted under ModelUsage/, got %q", usageID)
	}
	if got := len(commitLog(t, c)) - before; got != 1 {
		t.Fatalf("aglog_usage must be one transaction, got %d commits", got)
	}

	doc := task3SessionDoc(t, c, usageID)
	if str(doc, "model") != "Model/newp/newm" || str(doc, "session") != st.SessionID {
		t.Fatalf("usage links wrong: %v", doc)
	}
	if str(doc, "at") != "2026-12-01T08:00:00Z" {
		t.Fatalf("at must normalize to UTC whole seconds, got %q", str(doc, "at"))
	}
	if str(doc, "reasoning_level") != "x" {
		t.Fatalf("reasoning_level must be trimmed, got %q", str(doc, "reasoning_level"))
	}
	if _, ok := doc["activity"]; ok {
		t.Fatalf("usage without activity must omit activity: %v", doc)
	}
	tel, ok := doc["telemetry"].(map[string]any)
	if !ok || tel["big"] != json.Number(bigJSON) {
		t.Fatalf("telemetry numeric fidelity lost: %T %v", doc["telemetry"], doc["telemetry"])
	}
	if nested := tel["nested"].([]any); nested[0] != json.Number("9007199254740995") || nested[1] != nil {
		t.Fatalf("nested telemetry fidelity lost: %v", tel["nested"])
	}
	pdoc := task3SessionDoc(t, c, "Provider/newp")
	if str(pdoc, "name") != "NewP" || str(pdoc, "endpoint") != "https://api.newp.example.com/v1" ||
		str(pdoc, "kind") != "cloud" {
		t.Fatalf("provider upsert wrong: %v", pdoc)
	}
	if _, ok := task3SessionDoc(t, c, "Model/newp/newm")["provider"]; !ok {
		t.Fatal("Model/newp/newm must carry its provider edge")
	}
	afterSession := task3SessionDoc(t, c, st.SessionID)
	if str(afterSession, "model") != "LegacyM" || str(afterSession, "provider") != "LegacyP" {
		t.Fatalf("aglog_usage must not modify legacy Session strings: %v", afterSession)
	}

	// Identical call = a second use with a distinct id, never an upsert.
	// (The baseline is 1: session start with model+provider created the
	// session-level ModelUsage; the legacy strings above prove that.)
	before = len(commitLog(t, c))
	baselineUsages := mcpUsageCount(t, c, "ModelUsage")
	res2 := mcpCall(t, cs, "aglog_usage", args)
	structured2 := mcpStructuredMap(t, res2)
	if structured2["usage"] == usageID {
		t.Fatalf("identical usage calls must get distinct runtime ids: %v", structured2["usage"])
	}
	if usages := mcpUsageCount(t, c, "ModelUsage"); usages != baselineUsages+1 {
		t.Fatalf("identical calls must create one new usage each, got %d -> %d", baselineUsages, usages)
	}
	if got := len(commitLog(t, c)) - before; got != 1 {
		t.Fatalf("second usage call must be one transaction, got %d commits", got)
	}
}

// TestMCPUsageExplicitNullTelemetry pins the present-null contract through
// the MCP inline value: telemetry:"null" stays a present sys:JSON null.
func TestMCPUsageExplicitNullTelemetry(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage Null")
	cs := newMCPSession(t)
	res := mcpCall(t, cs, "aglog_usage", map[string]any{
		"provider": "P", "model": "M", "session": st.SessionID, "telemetry": nil,
	})
	structured := mcpStructuredMap(t, res)
	doc := task3SessionDoc(t, c, structured["usage"].(string))
	v, present := doc["telemetry"]
	if !present || v != nil {
		t.Fatalf("present null telemetry must stay present as null, got present=%v value=%#v", present, v)
	}
}

// TestMCPUsageActivityResolution pins the session-resolution contract:
// an activity alone resolves its own session; an activity that belongs to
// another session is rejected before any write.
func TestMCPUsageActivityResolution(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	s1 := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage Act 1")
	if err := CmdLog([]string{"--kind", "implement", "--summary", "usage target"}); err != nil {
		t.Fatal(err)
	}
	state, _, _ := ReadState()
	activityID := state.LastActivityID
	cs := newMCPSession(t)

	// Activity alone resolves its own session.
	res := mcpCall(t, cs, "aglog_usage", map[string]any{
		"provider": "P", "model": "M", "activity": activityID,
	})
	structured := mcpStructuredMap(t, res)
	if structured["session"] != s1.SessionID || structured["activity"] != activityID {
		t.Fatalf("activity must resolve its own session: %v", structured)
	}
	doc := task3SessionDoc(t, c, structured["usage"].(string))
	if str(doc, "activity") != activityID {
		t.Fatalf("activity-linked usage must store the activity: %v", doc)
	}

	// A second active session does not override the activity's session.
	s2 := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage Act 2")
	beforeCommits := len(commitLog(t, c))
	beforeProviders := mcpUsageCount(t, c, "Provider")
	beforeUsages := mcpUsageCount(t, c, "ModelUsage")
	mcpExpectError(t, cs, "aglog_usage", map[string]any{
		"provider": "P2", "model": "M2", "session": s2.SessionID, "activity": activityID,
	}, "belongs to session")
	if len(commitLog(t, c)) != beforeCommits ||
		mcpUsageCount(t, c, "Provider") != beforeProviders ||
		mcpUsageCount(t, c, "ModelUsage") != beforeUsages {
		t.Fatal("cross-session activity must leave zero writes")
	}
}

// TestMCPUsageValidationZeroWrites pins the refusal set (M008-AC-7) with
// no-partial-write assertions: required inputs, strict at, malformed
// provider endpoints and cross-field metadata rules are all rejected
// before any Provider/Model/ModelUsage write.
func TestMCPUsageValidationZeroWrites(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage Errors")
	cs := newMCPSession(t)

	baselineCommits := len(commitLog(t, c))
	assertNoWrites := func(label string, res *mcp.CallToolResult) {
		t.Helper()
		if !res.IsError {
			t.Fatalf("%s: expected tool error, got success: %+v", label, res.StructuredContent)
		}
		if len(commitLog(t, c)) != baselineCommits ||
			mcpUsageCount(t, c, "Provider") != 0 ||
			mcpUsageCount(t, c, "Model") != 0 ||
			mcpUsageCount(t, c, "ModelUsage") != 0 {
			t.Fatalf("%s: invalid input left partial writes", label)
		}
	}

	// Schema-required inputs: provider and model must be present.
	for _, args := range []map[string]any{
		{"model": "M"},
		{"provider": "P"},
	} {
		assertNoWrites("missing required input", mcpCall(t, cs, "aglog_usage", args))
	}
	// Empty strings pass the schema but fail the domain blank check.
	assertNoWrites("empty provider", mcpCall(t, cs, "aglog_usage", map[string]any{"provider": "", "model": "M"}))
	assertNoWrites("empty model", mcpCall(t, cs, "aglog_usage", map[string]any{"provider": "P", "model": "  "}))

	// Strict RFC3339 at (the CLI's parseAt rules, shared by MCP).
	for _, at := range []string{
		"not-a-time", "2026-13-01T00:00:00Z", "2026-01-01T00:00:00+24:00",
		"2026-01-01 00:00:00Z", "2026-01-01T00:00:00", "2026-02-30T00:00:00Z",
	} {
		assertNoWrites("at "+at, mcpCall(t, cs, "aglog_usage", map[string]any{
			"provider": "P", "model": "M", "at": at,
		}))
	}
	// Malformed provider endpoints (spec §3.2): non-http(s), empty host,
	// userinfo, query and fragment are all rejected before any write.
	for _, ep := range []string{
		"ftp://example.com", "https://", "https:///path",
		"http://user@example.com", "https://example.com?x=1", "https://example.com#frag",
	} {
		assertNoWrites("endpoint "+ep, mcpCall(t, cs, "aglog_usage", map[string]any{
			"provider": "P", "model": "M", "provider_endpoint": ep,
		}))
	}
	// Valid endpoint forms (path and port) are accepted and stored exactly
	// after trimming.
	res := mcpCall(t, cs, "aglog_usage", map[string]any{
		"provider": "Ep", "model": "M", "provider_endpoint": "  https://api.ep.example.com:8443/v1  ",
	})
	structured := mcpStructuredMap(t, res)
	if _, found := task3SessionDoc(t, c, structured["provider"].(string))["endpoint"]; !found {
		t.Fatal("valid endpoint with port and path must be stored")
	}
	pdoc := task3SessionDoc(t, c, "Provider/ep")
	if str(pdoc, "endpoint") != "https://api.ep.example.com:8443/v1" {
		t.Fatalf("endpoint must be stored exactly after trimming, got %q", str(pdoc, "endpoint"))
	}
}

// TestMCPUsageCLIMCPStoredDocumentEquality pins the M008-AC-7 clause that
// CLI and MCP writes produce identical stored documents: the same usage
// written through `aglog usage add` and aglog_usage differs only in the
// server-minted id and now-defaulted at.
func TestMCPUsageCLIMCPStoredDocumentEquality(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Usage Equal")
	cs := newMCPSession(t)

	cli := task3UsageAdd(t, "--provider", "EqP", "--model", "EqM", "--session", st.SessionID,
		"--reasoning-level", "high", "--at", "2026-12-01T00:00:00Z")
	res := mcpCall(t, cs, "aglog_usage", map[string]any{
		"provider": "EqP", "model": "EqM", "session": st.SessionID,
		"reasoning_level": "high", "at": "2026-12-01T00:00:00Z",
	})
	structured := mcpStructuredMap(t, res)
	if structured["usage"] == cli["usage"] {
		t.Fatalf("CLI and MCP usages must be distinct per-use ids: %v", structured["usage"])
	}

	cliDoc := task3SessionDoc(t, c, cli["usage"].(string))
	mcpDoc := task3SessionDoc(t, c, structured["usage"].(string))
	delete(cliDoc, "@id")
	delete(mcpDoc, "@id")
	if !reflect.DeepEqual(cliDoc, mcpDoc) {
		t.Fatalf("CLI and MCP must store identical usage documents:\ncli %v\nmcp %v", cliDoc, mcpDoc)
	}
}

// TestMCPHarnessRmSchema is the schema-dump gate for aglog_harness_rm:
// id/dry_run are declared, id is required, the schema stays
// additionalProperties:false, and the description states the orphan guard
// and atomic delete.
func TestMCPHarnessRmSchema(t *testing.T) {
	cs := newMCPSession(t)
	schema, desc := mcpToolSchema(t, cs, "aglog_harness_rm")
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("aglog_harness_rm top-level schema must keep additionalProperties:false, got %v", schema["additionalProperties"])
	}
	props := mcpSchemaProps(t, schema)
	for _, p := range []string{"id", "dry_run"} {
		if _, ok := props[p]; !ok {
			t.Errorf("aglog_harness_rm schema missing %q: %v", p, props)
		}
	}
	required := mcpSchemaRequired(t, schema)
	sort.Strings(required)
	if strings.Join(required, ",") != "id" {
		t.Errorf("aglog_harness_rm required = %v, want [id]", required)
	}
	for _, want := range []string{"orphaned", "Actor.instance_of", "atomic", "dry_run"} {
		if !strings.Contains(desc, want) {
			t.Errorf("aglog_harness_rm description must mention %q: %q", want, desc)
		}
	}
}

func TestMCPHarnessRmTool(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedHarness(t, c, "AgentHarness/hermes-desktop", "hermes-desktop")
	cs := newMCPSession(t)

	res := mcpCall(t, cs, "aglog_harness_rm", map[string]any{
		"id": "AgentHarness/hermes-desktop", "dry_run": true,
	})
	var out HarnessRemoveResult
	mcpDecode(t, res, &out)
	if !out.DryRun || out.Deleted || out.Name != "hermes-desktop" {
		t.Fatalf("dry-run structured output = %+v", out)
	}
	if _, found, err := c.GetOne("AgentHarness/hermes-desktop"); err != nil || !found {
		t.Fatalf("dry run must not delete: found=%v err=%v", found, err)
	}

	res = mcpCall(t, cs, "aglog_harness_rm", map[string]any{
		"id": "AgentHarness/hermes-desktop",
	})
	mcpDecode(t, res, &out)
	if !out.Deleted || out.DryRun {
		t.Fatalf("delete structured output = %+v", out)
	}
	if _, found, err := c.GetOne("AgentHarness/hermes-desktop"); err != nil {
		t.Fatal(err)
	} else if found {
		t.Fatal("harness still present after MCP delete")
	}
}

// TestMCPActorRemintSchema is the schema-dump gate for aglog_actor_remint
// (M008-AC-7): from/to/dry_run are declared, from/to are required, the
// schema stays additionalProperties:false, and the description explains
// the collision, rebirth repair, idempotency and external-pin behavior.
func TestMCPActorRemintSchema(t *testing.T) {
	cs := newMCPSession(t)
	schema, desc := mcpToolSchema(t, cs, "aglog_actor_remint")
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("aglog_actor_remint top-level schema must keep additionalProperties:false, got %v", schema["additionalProperties"])
	}
	props := mcpSchemaProps(t, schema)
	for _, p := range []string{"from", "to", "dry_run"} {
		if _, ok := props[p]; !ok {
			t.Errorf("aglog_actor_remint schema missing %q: %v", p, props)
		}
	}
	required := mcpSchemaRequired(t, schema)
	sort.Strings(required)
	if strings.Join(required, ",") != "from,to" {
		t.Errorf("aglog_actor_remint required = %v, want [from to]", required)
	}
	for _, want := range []string{"collision", "repair", "idempotent", "External references", "dry_run"} {
		if !strings.Contains(desc, want) {
			t.Errorf("aglog_actor_remint description must mention %q: %q", want, desc)
		}
	}
}

// remintStructuredShape pins the review note: the MCP structured output is
// the DOMAIN RemintResult exactly — from/to/sessions/activities/actors/
// identity_entries/state_file/dry_run/repair — and never the CLI-only
// state_file_would_change field, so CLI and MCP results stay comparable.
func remintStructuredShape(t *testing.T, structured map[string]any) {
	t.Helper()
	want := map[string]bool{
		"from": false, "to": false, "sessions": false, "activities": false,
		"actors": false, "identity_entries": false, "state_file": false, "dry_run": false,
		"repair": false,
	}
	for k := range structured {
		if _, ok := want[k]; !ok {
			t.Fatalf("aglog_actor_remint structured output carries non-domain key %q: %v", k, structured)
		}
		want[k] = true
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("aglog_actor_remint structured output missing domain key %q: %v", k, structured)
		}
	}
	if _, ok := structured["state_file_would_change"]; ok {
		t.Fatalf("aglog_actor_remint must not expose the CLI-only state_file_would_change: %v", structured)
	}
}

// TestMCPActorRemintRoundTrip is the live in-memory gate: dry-run reports
// the plan with zero writes, apply rewrites the graph and state file, and
// the source-absent re-run is the idempotent repair.
func TestMCPActorRemintRoundTrip(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	cs := newMCPSession(t)

	// Dry run: the plan, zero writes, no state change.
	beforeCommits := len(commitLog(t, c))
	beforeState, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}
	res := mcpCall(t, cs, "aglog_actor_remint", map[string]any{
		"from": seed.Source, "to": seed.Target, "dry_run": true,
	})
	structured := mcpStructuredMap(t, res)
	remintStructuredShape(t, structured)
	if structured["from"] != seed.Source || structured["to"] != seed.Target || structured["dry_run"] != true ||
		structured["sessions"] != json.Number("1") || structured["activities"] != json.Number("1") ||
		structured["actors"] != json.Number("1") || structured["identity_entries"] != json.Number("2") ||
		structured["state_file"] != true {
		t.Fatalf("dry-run plan wrong: %v", structured)
	}
	if _, found, _ := c.GetOne(seed.Source); !found {
		t.Fatal("dry-run deleted the source")
	}
	if _, found, _ := c.GetOne(seed.Target); found {
		t.Fatal("dry-run created the target")
	}
	if len(commitLog(t, c)) != beforeCommits {
		t.Fatal("dry-run wrote a commit")
	}
	afterState, _ := os.ReadFile(StateFile)
	if string(afterState) != string(beforeState) {
		t.Fatal("dry-run rewrote state")
	}

	// Apply: one atomic rewrite, state file repaired to the target id.
	res = mcpCall(t, cs, "aglog_actor_remint", map[string]any{
		"from": seed.Source, "to": seed.Target,
	})
	structured = mcpStructuredMap(t, res)
	remintStructuredShape(t, structured)
	if structured["dry_run"] != false || structured["state_file"] != true {
		t.Fatalf("apply result wrong: %v", structured)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("apply must delete the source actor")
	}
	target, found, err := c.GetOne(seed.Target)
	if err != nil || !found {
		t.Fatalf("apply must create the target: found=%v err=%v", found, err)
	}
	if str(target, "instance_of") != seed.Harness || str(target, "operated_by") != seed.Owner {
		t.Fatalf("target must preserve harness and owner: %v", target)
	}
	if st := remintState(t); st.Actor != seed.Target {
		t.Fatalf("state actor = %q, want %q", st.Actor, seed.Target)
	}

	// Idempotent re-run (source absent): no graph changes, no commit.
	beforeCommits = len(commitLog(t, c))
	res = mcpCall(t, cs, "aglog_actor_remint", map[string]any{
		"from": seed.Source, "to": seed.Target,
	})
	structured = mcpStructuredMap(t, res)
	remintStructuredShape(t, structured)
	if structured["sessions"] != json.Number("0") || structured["activities"] != json.Number("0") ||
		structured["actors"] != json.Number("0") || structured["identity_entries"] != json.Number("0") ||
		structured["state_file"] != false {
		t.Fatalf("idempotent re-run must report no changes: %v", structured)
	}
	if len(commitLog(t, c)) != beforeCommits {
		t.Fatal("idempotent re-run wrote a commit")
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("idempotent re-run must not recreate the legacy actor")
	}
}

// TestMCPActorRemintRefusals pins the MCP refusal set: target collision
// and malformed id shapes are tool errors with zero writes, and from/to
// are schema-required.
func TestMCPActorRemintRefusals(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	cs := newMCPSession(t)

	// Target collision the repair must not absorb (a DIFFERENT human
	// operates the existing target): refused, zero writes (no commit,
	// source intact, target untouched, state file untouched).
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/other", "name": "Other", "actor_type": "human"},
		{"@type": "Actor", "@id": seed.Target, "name": "already here", "actor_type": "agent",
			"operated_by": "Actor/other"},
	}, "tester", "target collision", false); err != nil {
		t.Fatal(err)
	}
	beforeCommits := len(commitLog(t, c))
	beforeState, _ := os.ReadFile(StateFile)
	mcpExpectError(t, cs, "aglog_actor_remint", map[string]any{
		"from": seed.Source, "to": seed.Target,
	}, "collision")
	if len(commitLog(t, c)) != beforeCommits {
		t.Fatal("collision wrote a commit")
	}
	if _, found, _ := c.GetOne(seed.Source); !found {
		t.Fatal("collision deleted the source")
	}
	afterTarget, _, _ := c.GetOne(seed.Target)
	if str(afterTarget, "name") != "already here" {
		t.Fatalf("collision overwrote the target: %v", afterTarget)
	}
	afterState, _ := os.ReadFile(StateFile)
	if string(afterState) != string(beforeState) {
		t.Fatal("collision rewrote state")
	}

	// Rebirth repair through the MCP tool: the same call against an
	// existing same-owner same-slug target repairs instead of refusing
	// (MCP parity with TestRemintActorRepairMode).
	if err := c.Replace(map[string]any{
		"@type": "Actor", "@id": seed.Target, "name": "hermes", "actor_type": "agent",
		"operated_by": seed.Owner, "instance_of": seed.Harness,
	}, "tester", "re-target to the real owner"); err != nil {
		t.Fatal(err)
	}
	res := mcpCall(t, cs, "aglog_actor_remint", map[string]any{
		"from": seed.Source, "to": seed.Target,
	})
	structured := mcpStructuredMap(t, res)
	remintStructuredShape(t, structured)
	if structured["repair"] != true {
		t.Fatalf("MCP rebirth repair must report repair:true: %v", structured)
	}
	if structured["sessions"] != json.Number("1") || structured["activities"] != json.Number("1") {
		t.Fatalf("MCP rebirth repair rewrite counts: %v", structured)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("MCP rebirth repair must delete the source")
	}

	// Malformed id shapes are refused by the shared domain validation.
	for _, args := range []map[string]any{
		{"from": "hermes", "to": seed.Target},
		{"from": seed.Source, "to": "Actor/jamie"},
		{"from": seed.Source, "to": "Actor/jamie/other"},
		{"from": seed.Source, "to": seed.Target, "extra": true},
	} {
		res := mcpCall(t, cs, "aglog_actor_remint", args)
		if !res.IsError {
			t.Fatalf("malformed re-mint input must be refused: %v", args)
		}
	}

	// from/to are schema-required.
	for _, args := range []map[string]any{
		{"to": seed.Target},
		{"from": seed.Source},
	} {
		res := mcpCall(t, cs, "aglog_actor_remint", args)
		if !res.IsError {
			t.Fatalf("missing required re-mint input must be refused: %v", args)
		}
	}
}

// TestMCPSessionSchema008 is the schema-dump gate for the aglog_session
// start additions (spec §3.2): harness, reasoning_level, provider_endpoint
// and provider_kind are declared, reasoning_level stays a plain string
// (NOT an enum) and the schema keeps additionalProperties:false.
func TestMCPSessionSchema008(t *testing.T) {
	cs := newMCPSession(t)
	schema, desc := mcpToolSchema(t, cs, "aglog_session")
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("aglog_session top-level schema must keep additionalProperties:false, got %v", schema["additionalProperties"])
	}
	props := mcpSchemaProps(t, schema)
	for _, p := range []string{"action", "project", "actor", "actor_type", "model", "provider",
		"harness", "reasoning_level", "provider_endpoint", "provider_kind"} {
		if _, ok := props[p]; !ok {
			t.Errorf("aglog_session schema missing %q: %v", p, props)
		}
	}
	rl, ok := props["reasoning_level"].(map[string]any)
	if !ok {
		t.Fatalf("reasoning_level schema = %T %v", props["reasoning_level"], props["reasoning_level"])
	}
	if _, hasEnum := rl["enum"]; hasEnum {
		t.Errorf("session reasoning_level must NOT be an enum: %v", rl)
	}
	if typ, hasType := rl["type"]; !hasType || typ != "string" {
		t.Errorf("session reasoning_level must be a plain string, got type %v", typ)
	}
	for _, want := range []string{"harness", "reasoning_level", "ModelUsage", "legacy", "owner-qualified"} {
		if !strings.Contains(desc, want) {
			t.Errorf("aglog_session description must mention %q: %q", want, desc)
		}
	}
}

// TestMCPSessionStartTelemetry008 is the live in-memory gate for the
// session-start dual write (spec §3.2): the 008 params upsert
// Provider/Model/AgentHarness, maintain the legacy Session strings and
// create exactly one session-level ModelUsage — all in the one
// transaction.
func TestMCPSessionStartTelemetry008(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	// A human owner exists first so alice/hermes is its owned agent.
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Session Owner")
	before := len(commitLog(t, c))
	cs := newMCPSession(t)

	res := mcpCall(t, cs, "aglog_session", map[string]any{
		"action":            "start",
		"actor":             "alice/hermes",
		"project":           "MCP Session 008",
		"model":             "GPT-4",
		"provider":          "OpenAI",
		"provider_endpoint": "  https://api.openai.com/v1  ",
		"provider_kind":     "cloud",
		"reasoning_level":   " high ",
		"harness":           "claude-code",
	})
	var out mcpSessionOut
	mcpDecode(t, res, &out)
	if !strings.HasPrefix(out.ID, "Session/") {
		t.Fatalf("session id = %q", out.ID)
	}
	if got := len(commitLog(t, c)) - before; got != 1 {
		t.Fatalf("session start must be one transaction, got %d commits", got)
	}

	sdoc := task3SessionDoc(t, c, out.ID)
	if str(sdoc, "model") != "GPT-4" || str(sdoc, "provider") != "OpenAI" {
		t.Fatalf("legacy session telemetry lost: %v", sdoc)
	}
	pdoc := task3SessionDoc(t, c, "Provider/openai")
	if str(pdoc, "name") != "OpenAI" || str(pdoc, "endpoint") != "https://api.openai.com/v1" ||
		str(pdoc, "kind") != "cloud" {
		t.Fatalf("provider upsert wrong: %v", pdoc)
	}
	if str(task3SessionDoc(t, c, "Model/openai/gpt-4"), "provider") != "Provider/openai" {
		t.Fatal("model upsert must carry the provider edge")
	}
	if str(task3SessionDoc(t, c, "AgentHarness/claude-code"), "name") != "claude-code" {
		t.Fatal("explicit harness must be upserted")
	}
	if str(task3SessionDoc(t, c, "Actor/alice/hermes"), "instance_of") != "AgentHarness/claude-code" {
		t.Fatal("actor instance_of must be set from the explicit harness")
	}

	usages, err := c.ModelUsages()
	if err != nil {
		t.Fatal(err)
	}
	if len(usages) != 1 {
		t.Fatalf("want exactly one session-level usage, got %d", len(usages))
	}
	u := usages[0]
	if u.ModelID() != "Model/openai/gpt-4" || u.SessionID() != out.ID ||
		u.At() != str(sdoc, "started_at") || u.ReasoningLevel() != "high" {
		t.Fatalf("session-level usage wrong: %+v", u)
	}
	if _, ok := u.Raw()["activity"]; ok {
		t.Fatalf("session-level usage must omit activity: %v", u.Raw())
	}

	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state: found=%v err=%v", found, err)
	}
	if st.SessionID != out.ID || st.Actor != "alice/hermes" || st.ProjectID != "Project/mcp-session-008" {
		t.Fatalf("state = %+v, want session %s", st, out.ID)
	}
}

// TestMCPSessionStartValidation008 pins the 008 refusal set with zero
// writes: reasoning without model+provider, provider metadata without a
// provider, malformed endpoints and a harness on a human actor are all
// rejected before any Session/Provider/Model/AgentHarness/ModelUsage
// write.
func TestMCPSessionStartValidation008(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	cs := newMCPSession(t)

	baselineCommits := len(commitLog(t, c))
	assertNoWrites := func(label string, args map[string]any, wantSub string) {
		t.Helper()
		mcpExpectError(t, cs, "aglog_session", args, wantSub)
		if len(commitLog(t, c)) != baselineCommits ||
			mcpUsageCount(t, c, "Session") != 0 ||
			mcpUsageCount(t, c, "Provider") != 0 ||
			mcpUsageCount(t, c, "Model") != 0 ||
			mcpUsageCount(t, c, "AgentHarness") != 0 ||
			mcpUsageCount(t, c, "ModelUsage") != 0 {
			t.Fatalf("%s: invalid session start left partial writes", label)
		}
	}

	assertNoWrites("reasoning without model/provider", map[string]any{
		"action": "start", "actor": "r01", "project": "No Model", "reasoning_level": "high",
	}, "requires both")
	assertNoWrites("endpoint without provider", map[string]any{
		"action": "start", "actor": "r02", "project": "No Provider", "provider_endpoint": "https://x.example.com",
	}, "provider endpoint requires a provider")
	assertNoWrites("kind without provider", map[string]any{
		"action": "start", "actor": "r03", "project": "No Provider Kind", "provider_kind": "cloud",
	}, "provider kind requires a provider")
	for _, ep := range []string{
		"ftp://example.com", "https://", "http://user@example.com",
		"https://example.com?x=1", "https://example.com#frag",
	} {
		assertNoWrites("malformed endpoint "+ep, map[string]any{
			"action": "start", "actor": "r04", "project": "Bad Endpoint",
			"provider": "P", "model": "M", "provider_endpoint": ep,
		}, "invalid provider endpoint")
	}
	assertNoWrites("human harness", map[string]any{
		"action": "start", "actor": "r05", "actor_type": "human", "project": "Human Harness", "harness": "h",
	}, "harness is valid only for non-human actors")
}

// TestMCPLinkDescriptionModelUsage pins the aglog_link description note:
// a ModelUsage subject is refused with the exact domain message.
func TestMCPLinkDescriptionModelUsage(t *testing.T) {
	cs := newMCPSession(t)
	_, desc := mcpToolSchema(t, cs, "aglog_link")
	if !strings.Contains(desc, "ModelUsage is not a valid link subject") {
		t.Fatalf("aglog_link description must document the ModelUsage subject rejection verbatim: %q", desc)
	}
}

// TestMCPLinkRejectsModelUsageSubject is the live in-memory gate for the
// spec's /link rule: a ModelUsage subject is a tool error with the exact
// message, and the stored ModelUsage.session is left unchanged (zero
// writes).
func TestMCPLinkRejectsModelUsageSubject(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "MCP Link Subject")
	cs := newMCPSession(t)

	res := mcpCall(t, cs, "aglog_usage", map[string]any{
		"provider": "P", "model": "M", "session": st.SessionID,
	})
	usageID := mcpStructuredMap(t, res)["usage"].(string)

	before, _, _ := c.GetOne(usageID)
	beforeCommits := len(commitLog(t, c))
	mcpExpectError(t, cs, "aglog_link", map[string]any{
		"subject": usageID, "predicate": "session", "object": st.SessionID,
	}, "ModelUsage is not a valid link subject")
	after, _, _ := c.GetOne(usageID)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected link mutated ModelUsage: before=%v after=%v", before, after)
	}
	if str(after, "session") != st.SessionID {
		t.Fatalf("ModelUsage.session must be unchanged, got %q", str(after, "session"))
	}
	if len(commitLog(t, c)) != beforeCommits {
		t.Fatal("rejected ModelUsage link wrote a commit")
	}
}
