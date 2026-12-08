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
	want := []string{"aglog_artifact", "aglog_know", "aglog_link", "aglog_log", "aglog_query", "aglog_session"}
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
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "start", "actor": "hermes"}, "actor and project")
	mcpExpectError(t, cs, "aglog_session", map[string]any{"action": "start", "project": "No Actor"}, "actor and project")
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
	if len(listRes.Tools) != 6 {
		t.Fatalf("stdio tool list = %d tools, want 6", len(listRes.Tools))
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
	if !strings.Contains(linkDesc, "17 link.rel") || !strings.Contains(linkDesc, "link-derived") {
		t.Errorf("aglog_link description must explain the 17-rel graph vocabulary and link-derived visibility: %q", linkDesc)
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
