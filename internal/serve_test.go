package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func serveSetup(t *testing.T) *httptest.Server {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Serve Test"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "implement", "--summary", "built the api", "--mentions", "terminusdb"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)
	return ts
}

func httpBody(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func httpPostJSON(t *testing.T, url string, payload any) (int, string) {
	t.Helper()
	body, _ := json.Marshal(payload)
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestServeEndpoints(t *testing.T) {
	ts := serveSetup(t)

	// meta
	code, body := httpBody(t, ts.URL+"/api/v1/meta")
	if code != 200 || !strings.Contains(body, `"product": "aglog"`) || !strings.Contains(body, `"up": true`) {
		t.Fatalf("meta: %d %s", code, body)
	}

	// graph
	code, body = httpBody(t, ts.URL+"/api/v1/graph?days=0")
	if code != 200 || !strings.Contains(body, `"Activity"`) || !strings.Contains(body, `"mentions"`) {
		t.Fatalf("graph: %d %s", code, body)
	}
	var g GraphJSON
	if err := json.Unmarshal([]byte(body), &g); err != nil || len(g.Nodes) == 0 || len(g.Links) == 0 {
		t.Fatalf("graph decode: %v %+v", err, g)
	}
	// project filter
	code, body = httpBody(t, ts.URL+"/api/v1/graph?project=Project/serve-test")
	if code != 200 || !strings.Contains(body, "Activity/") {
		t.Fatalf("graph(project): %d %s", code, body)
	}

	// doc + spec §3.1 error shape
	code, body = httpBody(t, ts.URL+"/api/v1/doc?id=Concept/terminusdb")
	if code != 200 || !strings.Contains(body, `"label": "terminusdb"`) {
		t.Fatalf("doc: %d %s", code, body)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/doc?id=Concept/missing")
	if code != 404 || !strings.Contains(body, `"code": "not_found"`) {
		t.Fatalf("doc 404: %d %s", code, body)
	}

	// projects (sorted array — must be [], never null)
	code, body = httpBody(t, ts.URL+"/api/v1/projects")
	if code != 200 || !strings.HasPrefix(strings.TrimSpace(body), "[") || !strings.Contains(body, "Serve Test") {
		t.Fatalf("projects: %d %s", code, body)
	}

	// timeline
	code, body = httpBody(t, ts.URL+"/api/v1/timeline?project=Project/serve-test")
	if code != 200 || !strings.Contains(body, `"activities"`) || !strings.Contains(body, `"sessions"`) {
		t.Fatalf("timeline: %d %s", code, body)
	}

	// workstream markdown
	code, body = httpBody(t, ts.URL+"/api/v1/workstream?project=Project/serve-test")
	if code != 200 || !strings.Contains(body, "# Workstream: Serve Test") {
		t.Fatalf("workstream: %d %s", code, body)
	}

	// review findings
	code, body = httpBody(t, ts.URL+"/api/v1/review?days=7")
	if code != 200 || !strings.Contains(body, `"findings"`) || !strings.Contains(body, `"counts"`) {
		t.Fatalf("review: %d %s", code, body)
	}

	// link POST round-trip (spec §3.2 /link — the only write)
	acts, err := NewClient(LoadConfig()).Activities()
	if err != nil || len(acts) == 0 {
		t.Fatalf("activities: %v %v", acts, err)
	}
	conceptID, err := EnsureConcept(NewClient(LoadConfig()), "serve-test-concept")
	if err != nil {
		t.Fatal(err)
	}
	code, body = httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{
		"subject": acts[0].ID(), "predicate": "mentions", "object": conceptID, "author": "desktop",
	})
	if code != 200 || !strings.Contains(body, `"result": "linked"`) {
		t.Fatalf("link: %d %s", code, body)
	}
	code, body = httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{ // idempotent
		"subject": acts[0].ID(), "predicate": "mentions", "object": conceptID,
	})
	if code != 200 || !strings.Contains(body, `"result": "already_linked"`) {
		t.Fatalf("link dedupe: %d %s", code, body)
	}
	code, body = httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{ // whitelist
		"subject": acts[0].ID(), "predicate": "hates", "object": conceptID,
	})
	if code != 400 || !strings.Contains(body, `"code": "predicate_not_allowed"`) {
		t.Fatalf("link whitelist: %d %s", code, body)
	}
	code, body = httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{ // missing object
		"subject": acts[0].ID(), "predicate": "mentions", "object": "Concept/does-not-exist",
	})
	if code != 404 || !strings.Contains(body, `"code": "not_found"`) {
		t.Fatalf("link 404: %d %s", code, body)
	}

	// bearer token gate (spec §3.1)
	tsAuth := httptest.NewServer(BuildMux(NewClient(LoadConfig()), "sekrit"))
	defer tsAuth.Close()
	code, _ = httpBody(t, tsAuth.URL+"/api/v1/meta")
	if code != 401 {
		t.Fatalf("token gate: %d", code)
	}
}

// TestSentinelErrors pins the sentinel contract the serve layer depends on:
// domain errors match errors.Is, their message texts stay byte-stable, and
// unrelated errors — even ones whose text contains "not found" — match
// nothing. That last property is the whole point of the refactor: message
// matching mapped any DB error containing "not found" to 404.
func TestSentinelErrors(t *testing.T) {
	// errProjectNotFound wraps ErrNotFound with the exact legacy message.
	err := errProjectNotFound("Project/missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatal("errProjectNotFound must match ErrNotFound")
	}
	if err.Error() != "project Project/missing not found" {
		t.Fatalf("message text must stay stable, got %q", err.Error())
	}
	// Unknown predicate wraps ErrPredicateNotAllowed (nil client is fine —
	// the check fires before any client use, as TestWriteFixtures relies on).
	_, err = ApplyLink(nil, "Activity/a1", "hates", "Concept/sacct", "")
	if !errors.Is(err, ErrPredicateNotAllowed) {
		t.Fatal("unknown-predicate error must match ErrPredicateNotAllowed")
	}
	want := `unknown predicate "hates" (allowed: about, actor, actors, co_mention, discovered_in, mentions, parent, part_of, produced, project, references, related_to, repositories, repository, session, supersedes)`
	if err.Error() != want {
		t.Fatalf("message text must stay stable (fixture contract):\n got %q\nwant %q", err.Error(), want)
	}
	// A plain error — even one mentioning "not found" in its text — must
	// match neither sentinel.
	plain := errors.New(`get Concept/x: HTTP 500: {"error":"document not found in schema"}`)
	if errors.Is(plain, ErrNotFound) {
		t.Fatal("plain error containing 'not found' must not match ErrNotFound")
	}
	if errors.Is(plain, ErrPredicateNotAllowed) {
		t.Fatal("plain error must not match ErrPredicateNotAllowed")
	}
	// The sentinels themselves are distinct values.
	if errors.Is(ErrNotFound, ErrPredicateNotAllowed) || errors.Is(ErrPredicateNotAllowed, ErrNotFound) {
		t.Fatal("sentinels must be distinct")
	}
}

// TestApplyLinkSentinelsLive pins the ErrNotFound wrapping of ApplyLink's
// subject/object miss paths against the live database.
func TestApplyLinkSentinelsLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	subject, err := EnsureConcept(c, "sentinel-subject")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ApplyLink(c, "Activity/does-not-exist", "mentions", subject, "")
	if !errors.Is(err, ErrNotFound) || err.Error() != "subject Activity/does-not-exist not found" {
		t.Fatalf("subject miss: %v", err)
	}
	_, err = ApplyLink(c, subject, "mentions", "Concept/does-not-exist", "")
	if !errors.Is(err, ErrNotFound) || err.Error() != "object Concept/does-not-exist not found" {
		t.Fatalf("object miss: %v", err)
	}
	// transport errors must NOT match ErrNotFound even though the client
	// talks to a dead URL — that path belongs to 500 server_error.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + l.Addr().String()
	l.Close()
	deadRes, deadErr := ApplyLink(NewClient(Config{URL: deadURL, User: "a", Key: "b", Account: "a", DB: "d"}),
		"Activity/x", "mentions", "Concept/y", "")
	if deadErr == nil || deadRes != "" {
		t.Fatal("expected transport error against dead URL")
	}
	if errors.Is(deadErr, ErrNotFound) || errors.Is(deadErr, ErrPredicateNotAllowed) {
		t.Fatalf("transport error must not match any sentinel: %v", deadErr)
	}
}

// TestServeLinkInvalidSubject pins the spec §3.2 ModelUsage-subject
// rejection through the HTTP surface: POST /api/v1/link must answer
// 400 invalid_subject with the exact contract message — even when the
// predicate is whitelisted (session) and the object exists — and the
// refused write must leave ModelUsage.session unchanged. RED before the
// serve mapping: ErrInvalidSubject fell to the 500 default.
func TestServeLinkInvalidSubject(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
		{"@type": "Session", "@id": "Session/one", "actor": "Actor/jamie", "started_at": nowUTC()},
		{"@type": "Session", "@id": "Session/two", "actor": "Actor/jamie", "started_at": nowUTC()},
		{"@type": "Provider", "@id": "Provider/openai", "name": "OpenAI"},
		{"@type": "Model", "@id": "Model/openai/gpt-4", "name": "GPT-4", "provider": "Provider/openai"},
		{"@type": "ModelUsage", "@id": "ModelUsage/u1", "model": "Model/openai/gpt-4",
			"session": "Session/one", "at": nowUTC()},
	}
	if _, err := c.Post(docs, "tester", "seed usage link subject", false); err != nil {
		t.Fatal(err)
	}
	before, found, err := c.GetOne("ModelUsage/u1")
	if err != nil || !found {
		t.Fatalf("usage missing: found=%v err=%v", found, err)
	}
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)
	code, body := httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{
		"subject": "ModelUsage/u1", "predicate": "session", "object": "Session/two",
		"author": "desktop",
	})
	if code != 400 || !strings.Contains(body, `"code": "invalid_subject"`) {
		t.Fatalf("ModelUsage /link subject must 400 invalid_subject: %d %s", code, body)
	}
	if !strings.Contains(body, "ModelUsage is not a valid link subject") {
		t.Fatalf("exact contract message missing: %d %s", code, body)
	}
	after, found, err := c.GetOne("ModelUsage/u1")
	if err != nil || !found {
		t.Fatalf("usage lost: found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected /link mutated ModelUsage: before=%v after=%v", before, after)
	}
	if str(after, "session") != "Session/one" {
		t.Fatalf("ModelUsage.session must stay Session/one, got %q", str(after, "session"))
	}
}

// TestReviewDefaultWindow pins the /review default window (spec §3.2:
// days defaults to 7 — the same default as the CLI's `aglog review`).
func TestReviewDefaultWindow(t *testing.T) {
	ts := serveSetup(t)
	code, body := httpBody(t, ts.URL+"/api/v1/review")
	if code != 200 || !strings.Contains(body, `"window_days": 7`) {
		t.Fatalf("review default window: %d %s", code, body)
	}
}

// TestServeNegativeDays pins the spec §3.2 clamp "non-integer and negative
// days values are treated as 0": ?days=-5 must not put the staleness cutoff
// in the future (which would flag every sessioned project stale).
func TestServeNegativeDays(t *testing.T) {
	ts := serveSetup(t)
	// RED before the clamp: -5 was honored verbatim → `"window_days": -5`.
	code, body := httpBody(t, ts.URL+"/api/v1/review?days=-5")
	if code != 200 || !strings.Contains(body, `"window_days": 0`) {
		t.Fatalf("review days=-5 must clamp to window_days 0: %d %s", code, body)
	}
	// /graph?days=-5 behaves as all-time (FetchGraph only filters days > 0).
	code, body = httpBody(t, ts.URL+"/api/v1/graph?days=-5")
	if code != 200 || !strings.Contains(body, "Activity/") {
		t.Fatalf("graph days=-5 must behave as all-time: %d %s", code, body)
	}
	// Regression pins (spec §3.2, pass already): explicit 0 and non-integer.
	code, body = httpBody(t, ts.URL+"/api/v1/review?days=0")
	if code != 200 || !strings.Contains(body, `"window_days": 0`) {
		t.Fatalf("review days=0: %d %s", code, body)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/review?days=abc")
	if code != 200 || !strings.Contains(body, `"window_days": 0`) {
		t.Fatalf("review days=abc: %d %s", code, body)
	}
}

// TestServeBearerPositivePath pins the accepted-token path of the bearer
// gate (only the 401 negative existed) — and, via the wrong/missing probes,
// the constant-time token comparison.
func TestServeBearerPositivePath(t *testing.T) {
	setupCmdDB(t)
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), "sekrit"))
	t.Cleanup(ts.Close)
	get := func(auth string) (int, string) {
		req, err := http.NewRequest("GET", ts.URL+"/api/v1/meta", nil)
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// correct token → 200 with the real meta payload
	code, body := get("Bearer sekrit")
	if code != 200 || !strings.Contains(body, `"product": "aglog"`) {
		t.Fatalf("correct bearer token must pass: %d %s", code, body)
	}
	if c, _ := get("Bearer wrong"); c != 401 {
		t.Fatalf("wrong token must 401: %d", c)
	}
	if c, _ := get("sekrit"); c != 401 {
		t.Fatalf("token without Bearer prefix must 401: %d", c)
	}
	if c, _ := get(""); c != 401 {
		t.Fatalf("missing token must 401: %d", c)
	}
}

// TestServeBadRequestPaths pins the §3.2 required-parameter 400s and the
// /link JSON-body 400 — each → 400 + bad_request.
func TestServeBadRequestPaths(t *testing.T) {
	ts := serveSetup(t)
	code, body := httpBody(t, ts.URL+"/api/v1/doc")
	if code != 400 || !strings.Contains(body, `"code": "bad_request"`) || !strings.Contains(body, "id parameter required") {
		t.Fatalf("doc without id: %d %s", code, body)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/timeline")
	if code != 400 || !strings.Contains(body, `"code": "bad_request"`) || !strings.Contains(body, "project parameter required") {
		t.Fatalf("timeline without project: %d %s", code, body)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/workstream")
	if code != 400 || !strings.Contains(body, `"code": "bad_request"`) || !strings.Contains(body, "project parameter required") {
		t.Fatalf("workstream without project: %d %s", code, body)
	}
	// /link with predicate+object but no subject → 400 before ApplyLink.
	code, body = httpPostJSON(t, ts.URL+"/api/v1/link", map[string]string{"predicate": "mentions", "object": "Concept/x"})
	if code != 400 || !strings.Contains(body, `"code": "bad_request"`) || !strings.Contains(body, "subject, predicate and object are required") {
		t.Fatalf("link missing subject: %d %s", code, body)
	}
	// /link with a malformed JSON body → 400 invalid JSON.
	resp, err := http.Post(ts.URL+"/api/v1/link", "application/json", strings.NewReader("{not json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(b), `"code": "bad_request"`) || !strings.Contains(string(b), "invalid JSON") {
		t.Fatalf("link invalid JSON: %d %s", resp.StatusCode, b)
	}
}

// TestServeTimelineNotFound pins the /timeline 404 envelope (spec §3.1),
// including the exact message text the sentinel wrapping must preserve.
func TestServeTimelineNotFound(t *testing.T) {
	ts := serveSetup(t)
	code, body := httpBody(t, ts.URL+"/api/v1/timeline?project=Project/missing")
	if code != 404 || !strings.Contains(body, `"code": "not_found"`) {
		t.Fatalf("timeline 404: %d %s", code, body)
	}
	if !strings.Contains(body, "project Project/missing not found") {
		t.Fatalf("timeline 404 message text must stay stable: %s", body)
	}
}

// TestServeServerErrorPath pins the 500 server_error envelope when the
// database is unreachable (spec §3.1). A just-closed local port stands in
// for "TerminusDB down"; t.Setenv auto-restores AGLOG_URL.
func TestServeServerErrorPath(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + l.Addr().String()
	l.Close() // release the port — nothing listens there anymore
	t.Setenv("AGLOG_URL", deadURL)
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)
	code, body := httpBody(t, ts.URL+"/api/v1/graph")
	if code != 500 || !strings.Contains(body, `"code": "server_error"`) {
		t.Fatalf("server_error envelope: %d %s", code, body)
	}
}

// TestServeLinkBodyLimit pins the 1 MiB request-body cap on POST /link
// (http.MaxBytesReader): a >1 MiB valid JSON body must yield 400
// bad_request, never reach ApplyLink. Uses a recorder instead of a real
// connection so the oversized upload cannot race the connection close.
func TestServeLinkBodyLimit(t *testing.T) {
	setupCmdDB(t)
	mux := BuildMux(NewClient(LoadConfig()), "")
	big := `{"subject":"Activity/x","predicate":"mentions","object":"Concept/y","pad":"` +
		strings.Repeat("x", 1<<20+4096) + `"}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/link", strings.NewReader(big)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code": "bad_request"`) {
		t.Fatalf("oversized /link body: %d %s", rec.Code, rec.Body.String())
	}
}

// fixtureFiles is the §3.3 fixture inventory, in inventory-table order.
var fixtureFiles = []string{
	"meta.json", "revisions.json", "graph.json", "graph-empty.json", "doc.json", "projects.json",
	"knowledge.json", "timeline.json", "workstream.md", "review.json", "cluster.json", "link.json",
	"error-not-found.json", "error-bad-request.json", "error-unauthorized.json",
	"error-predicate-not-allowed.json",
}

// fixtureCorpusDocs is the §3.3 conformance corpus: the in-memory document
// set every fixture (and the cluster unit tests) render from — fixed data,
// no database, no network.
type fixtureCorpusDocs struct {
	actors       []Actor
	projects     []Project
	sessions     []Session
	activities   []Activity
	knowledge    []Knowledge
	concepts     []Concept
	artifacts    []Artifact
	repositories []Repository
	// nameEntries are the NameEntry documents the corpus's project names
	// history references (migration 005 — /projects materializes them).
	nameEntries []NameEntry
	// identityEntries are the IdentityEntry documents the corpus actors'
	// identities reference (migration 006 — /graph materializes them into
	// the Actor nodes).
	identityEntries []IdentityEntry
}

// fixtureCorpus builds the conformance corpus (verbatim the set the
// committed fixtures were generated from; see the per-document comments for
// the spec amendment each row exercises).
func fixtureCorpus() fixtureCorpusDocs {
	return fixtureCorpusDocs{
		projects: []Project{parseProject(map[string]any{"@id": "Project/xdmod", "name": "xdmod",
			"description": "portal", "repositories": []any{"Repository/aglog"},
			// Migration 005: the project's names-history reference — the
			// pre-portal name with its closed validity interval
			// (/projects materializes the entry; the current name is the
			// live `name` label, history entries are PAST names only).
			"names": []any{"NameEntry/xdmod-prior"}})},
		nameEntries: []NameEntry{parseNameEntry(map[string]any{"@id": "NameEntry/xdmod-prior",
			"name": "XDMoD Usage Portal", "valid_from": "2026-11-01T09:00:00Z",
			"valid_to": "2026-11-20T09:00:00Z"})},
		sessions: []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
			"project": "Project/xdmod", "started_at": "2026-11-29T09:00:00Z", "summary": "debugging",
			"repository": "Repository/aglog"}),
			// s2 exercises the 13th link.rel (spec §3.2 amendment): the
			// Session→Session delegation edge — s2 was parented by s1.
			parseSession(map[string]any{"@id": "Session/s2", "actor": "Actor/hermes",
				"project": "Project/xdmod", "started_at": "2026-11-29T12:00:00Z",
				"summary": "serve tour subagent", "parent": "Session/s1"})},
		activities: []Activity{
			// Task 18g: every activity carries its actors set explicitly
			// (actors = the session's primary actor by default).
			parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
				"summary": "fixed parser regex", "at": "2026-11-29T10:00:00Z", "session": "Session/s1",
				"mentions": []any{"Concept/sacct"}, "produced": []any{}, "actors": []any{"Actor/hermes"},
				"outcome": "ok"}),
			// a2 exercises the produced/part_of/related_to edge family.
			parseActivity(map[string]any{"@id": "Activity/a2", "kind": "implement",
				"summary": "built csv export of usage", "at": "2026-11-29T11:00:00Z", "session": "Session/s1",
				"part_of": "Activity/a1", "mentions": []any{},
				"produced": []any{"Artifact/report-csv"}, "related_to": []any{"Activity/a1"},
				"actors": []any{"Actor/hermes"}, "outcome": "ok"}),
			// a3 is the outcome-less demo row (spec §8 amendment): clearly
			// labeled residue, NO outcome — the corpus must exercise the 5th
			// review kind, activity_without_outcome. It carries a mention so
			// it stays clean on the other activity checks.
			parseActivity(map[string]any{"@id": "Activity/a3", "kind": "verify",
				"summary": "acceptance smoke: booted the serve tour (residue — no outcome recorded)",
				"at":      "2026-11-29T12:30:00Z", "session": "Session/s2",
				"mentions": []any{"Concept/sacct"}, "produced": []any{}, "related_to": []any{},
				"actors": []any{"Actor/hermes"}}),
			// a4 exercises the actor model (Task 18g): a DEVIATING activity —
			// its actor is the human jamie, not the session primary hermes, so
			// the graph payload carries the deviation edge (Activity--actors-->
			// Actor/jamie). It carries an outcome AND a mention so review.json
			// regenerates with unchanged findings (the 18f data-complete-corpus
			// rule).
			parseActivity(map[string]any{"@id": "Activity/a4", "kind": "decide",
				"summary": "pair review of csv export with jamie (human co-author)",
				"at":      "2026-11-29T13:00:00Z", "session": "Session/s1",
				"mentions": []any{"Concept/sacct"}, "produced": []any{},
				"actors": []any{"Actor/jamie"}, "outcome": "ok"}),
		},
		knowledge: []Knowledge{
			parseKnowledge(map[string]any{"@id": "Knowledge/k1",
				"statement": "ElapsedRaw is seconds", "at": "2026-11-29T10:05:00Z",
				"discovered_in": "Activity/a1", "about": []any{}}),
			// k2 exercises the about/supersedes edge family.
			parseKnowledge(map[string]any{"@id": "Knowledge/k2",
				"statement": "sacct Elapsed counts wall-clock seconds", "at": "2026-11-29T11:30:00Z",
				"discovered_in": "Activity/a2", "about": []any{"Concept/sacct"},
				"supersedes": "Knowledge/k1"}),
		},
		concepts: []Concept{parseConcept(map[string]any{"@id": "Concept/sacct", "label": "sacct"})},
		// Task 18g: the corpus carries a human Actor alongside the AI primary —
		// actor_type exercises the type vocabulary and the deviation edge.
		// Migration 006 adds the identity/tenancy wire: hermes is jamie's
		// agent (operated_by → the human, the 16th link.rel) and both
		// actors carry identity handles — the fixture pins the /graph node
		// payload the client inspector renders (handle+context, the owner
		// edge) without touching the cluster vectors (identity entries
		// are not nodes; the operated_by link is invisible to the kNN
		// stubs).
		actors: []Actor{
			parseActor(map[string]any{"@id": "Actor/hermes", "name": "hermes", "actor_type": "agent",
				"identities": []any{"IdentityEntry/hermes-glm"}, "operated_by": "Actor/jamie"}),
			parseActor(map[string]any{"@id": "Actor/jamie", "name": "jamie", "actor_type": "human",
				"identities": []any{"IdentityEntry/jamie-github"}}),
		},
		identityEntries: []IdentityEntry{
			parseIdentityEntry(map[string]any{"@id": "IdentityEntry/hermes-glm",
				"handle": "glm", "context": "model"}),
			parseIdentityEntry(map[string]any{"@id": "IdentityEntry/jamie-github",
				"handle": "kj4tbt", "context": "github"}),
		},
		// The Artifact completes the §3.2 node-type set.
		artifacts: []Artifact{parseArtifact(map[string]any{"@id": "Artifact/report-csv",
			"locator": "report.csv", "kind": "report", "at": "2026-11-29T11:15:00Z",
			"repository": "Repository/aglog"})},
		// Task 18e: the Repository node completes the 8-kind node-type set; the
		// seed corpus carries all three new edge kinds (project.repositories,
		// session.repository, artifact.repository).
		repositories: []Repository{parseRepository(map[string]any{"@id": "Repository/aglog",
			"name": "aglog", "remote": "https://example.com/aglog.git"})},
	}
}

// fixtureCorpusGraph renders the corpus through BuildGraph — the same node
// universe graph.json commits, which the cluster tests reuse as their
// assignment universe.
func fixtureCorpusGraph(t *testing.T) GraphJSON {
	t.Helper()
	corpus := fixtureCorpus()
	return BuildGraph(corpus.actors, corpus.projects, corpus.sessions, corpus.activities,
		corpus.knowledge, corpus.concepts, corpus.artifacts, corpus.repositories, corpus.identityEntries)
}

// seedFixtureCorpus posts the conformance corpus in dependency order:
// referenced documents precede their referrers, and owned actors follow
// their owners. Shared by the /knowledge and /timeline live-vs-fixture
// conformance tests.
func seedFixtureCorpus(t *testing.T, c *Client) {
	t.Helper()
	corpus := fixtureCorpus()
	docs := make([]map[string]any, 0, len(corpus.actors)+len(corpus.identityEntries)+
		len(corpus.repositories)+len(corpus.nameEntries)+len(corpus.projects)+
		len(corpus.concepts)+len(corpus.sessions)+len(corpus.activities)+
		len(corpus.artifacts)+len(corpus.knowledge))
	for _, e := range corpus.identityEntries {
		docs = append(docs, e.Raw())
	}
	// Actors with no operated_by owner first (hermes references jamie).
	for _, a := range corpus.actors {
		if a.OperatedBy() == "" {
			docs = append(docs, a.Raw())
		}
	}
	for _, a := range corpus.actors {
		if a.OperatedBy() != "" {
			docs = append(docs, a.Raw())
		}
	}
	for _, r := range corpus.repositories {
		docs = append(docs, r.Raw())
	}
	for _, e := range corpus.nameEntries {
		docs = append(docs, e.Raw())
	}
	for _, p := range corpus.projects {
		docs = append(docs, p.Raw())
	}
	for _, c := range corpus.concepts {
		docs = append(docs, c.Raw())
	}
	for _, s := range corpus.sessions {
		docs = append(docs, s.Raw())
	}
	for _, a := range corpus.artifacts {
		docs = append(docs, a.Raw())
	}
	for _, a := range corpus.activities {
		docs = append(docs, a.Raw())
	}
	for _, k := range corpus.knowledge {
		docs = append(docs, k.Raw())
	}
	if _, err := c.Post(docs, "tester", "seed fixture corpus for live conformance", false); err != nil {
		t.Fatalf("seed fixture corpus: %v", err)
	}
}

// clusterFixtureVectorHits stubs the vector-index seam for cluster.json
// (§3.3: fixtures are in-memory, no network). Each entry mirrors what
// /api/search vector mode returns for that document's own embedded text —
// the document itself first at distance ~0 — with distances shaped by the
// corpus's two clearly-distinct subject groups: {a2,a3,a4} (the csv-export
// workstream; a3's acceptance smoke covered that work) and {a1,k1,k2} (the
// sacct parser / elapsed-semantics family). a3's list carries a deliberate
// boundary tie (a4 and k2 both at 0.60) so the fixture pins the stable
// id-order tie-break; the input order is scrambled to prove selection is
// order-independent.
//
// Migration 003 (embedding coverage) grows the embedded set: Concept/sacct
// and Project/xdmod now carry vectors and cluster semantically instead of
// as singletons. The concept joins the sacct/elapsed family (its prose IS
// that family's subject); the project — a usage-analytics portal — joins the
// csv-export-of-usage workstream. The kNN graph is undirected, so the two
// new nodes' own selections are what merge them; the six M2.5b lists keep
// their distances (and the pinned tie-break) unchanged.
func clusterFixtureVectorHits() map[string][]clusterNeighbor {
	return map[string][]clusterNeighbor{
		"Activity/a1": {
			{"Activity/a3", 0.90}, {"Knowledge/k2", 0.66}, {"Activity/a1", 0.0},
			{"Activity/a2", 0.80}, {"Knowledge/k1", 0.70}, {"Activity/a4", 0.78},
		},
		"Activity/a2": {
			{"Knowledge/k2", 0.82}, {"Activity/a2", 0.0}, {"Activity/a4", 0.40},
			{"Knowledge/k1", 0.85}, {"Activity/a3", 0.55}, {"Activity/a1", 0.80},
		},
		"Activity/a3": {
			{"Knowledge/k1", 0.90}, {"Activity/a2", 0.50}, {"Knowledge/k2", 0.60},
			{"Activity/a3", 0.0}, {"Activity/a1", 0.88}, {"Activity/a4", 0.60},
		},
		"Activity/a4": {
			{"Activity/a4", 0.0}, {"Activity/a3", 0.60}, {"Knowledge/k1", 0.88},
			{"Activity/a2", 0.40}, {"Knowledge/k2", 0.84}, {"Activity/a1", 0.78},
		},
		"Knowledge/k1": {
			{"Activity/a3", 0.90}, {"Knowledge/k1", 0.0}, {"Knowledge/k2", 0.35},
			{"Activity/a4", 0.88}, {"Activity/a1", 0.70}, {"Activity/a2", 0.85},
		},
		"Knowledge/k2": {
			{"Activity/a2", 0.83}, {"Knowledge/k1", 0.35}, {"Activity/a3", 0.86},
			{"Knowledge/k2", 0.0}, {"Activity/a1", 0.66}, {"Activity/a4", 0.84},
		},
		"Concept/sacct": {
			{"Concept/sacct", 0.0}, {"Knowledge/k1", 0.30}, {"Project/xdmod", 0.80},
			{"Knowledge/k2", 0.38}, {"Activity/a1", 0.50}, {"Activity/a4", 0.88},
		},
		"Project/xdmod": {
			{"Activity/a2", 0.45}, {"Project/xdmod", 0.0}, {"Activity/a3", 0.58},
			{"Activity/a4", 0.66}, {"Concept/sacct", 0.85}, {"Knowledge/k1", 0.90},
		},
	}
}

// fixtureRevision pins /meta's revision field (M2.12): the head commit of
// the fixture corpus's synthetic history — self-consistent with
// revisions.json's first row (a plausible TerminusDB commit id shape).
const fixtureRevision = "q7x2v9m4k8t3w6y1c5r0b9d4f7h2j5ln"

// fixtureRevisions is the synthetic commit history revisions.json pins:
// shaped like the corpus's own narrative (schema apply, corpus commit,
// review pin) on the fixed fixture clock, newest-first. The wire payload
// is built by the production buildRevisions path, so the fixture pins
// the real DTO shape, ordering and timestamp rendering.
func fixtureRevisions() []Commit {
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := func(min int) float64 {
		return float64(t0.Add(-time.Duration(min) * time.Minute).Unix())
	}
	return []Commit{
		{ID: fixtureRevision, Timestamp: at(0), Author: "aglog", Message: "review findings over the fixture corpus"},
		{ID: "n4c8b2v6x9q3t7w5y1r0d4f8h2j6l5zn", Timestamp: at(2), Author: "hermes", Message: "log fixture corpus (activities, knowledge, artifacts)"},
		{ID: "a1d5g9j3m7p1s4v8x2z6c0e4i8k2m6yn", Timestamp: at(5), Author: "aglog", Message: "apply agentlog schema"},
	}
}

// fixtureKnowledgeReadBackDoc renders a corpus Knowledge document in the shape
// TerminusDB's ReadDocument returns. The engine does not persist an empty
// Set, so a Knowledge written with `about: []` reads back with no `about`
// property at all (verified live: Knowledge/k1). The fixture must pin the
// read-back shape, not the writer's explicit empty array — otherwise the
// golden claims a field the live response does not carry.
func fixtureKnowledgeReadBackDoc(k Knowledge) map[string]any {
	raw := k.Raw()
	if len(k.About()) == 0 {
		delete(raw, "about")
	}
	return raw
}

// writeFixturesTo renders the full §3.3 conformance fixture set into dir.
// Deterministic: in-memory documents, fixed clock, no live server, no
// network. Shared by the env-gated writer (TestWriteFixtures) and the
// always-on drift guard (TestFixtureDriftGuard).
func writeFixturesTo(t *testing.T, dir string) {
	t.Helper()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	corpus := fixtureCorpus()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, v any) {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRaw := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Error fixtures are derived from errorEnvelope — the same construction
	// writeErr uses — with the exact messages the handlers emit (fidelity).
	_, predErr := ApplyLink(nil, "Activity/a1", "hates", "Concept/sacct", "")
	if predErr == nil {
		t.Fatal("expected unknown-predicate error for fixture message")
	}

	// Full §3.3 inventory.
	write("meta.json", map[string]any{"product": "aglog", "version": aglogVersion, "api": 1,
		"database": "admin/agentlog", "up": true, "revision": fixtureRevision})
	// revisions.json pins GET /api/v1/revisions over the corpus's own
	// (synthetic) commit history — §3.3's no-network rule applies (/api/log
	// is a live server call), but the DTO, ordering and limit semantics are
	// the production buildRevisions path. meta.json's revision is the
	// newest commit, keeping the two fixtures self-consistent.
	write("revisions.json", buildRevisions(fixtureRevisions(), revisionsLimitDefault))
	g := BuildGraph(corpus.actors, corpus.projects, corpus.sessions, corpus.activities,
		corpus.knowledge, corpus.concepts, corpus.artifacts, corpus.repositories, corpus.identityEntries)
	write("graph.json", g)
	write("graph-empty.json", BuildGraph(nil, nil, nil, nil, nil, nil, nil, nil, nil))
	write("doc.json", map[string]any{"@type": "Concept", "@id": "Concept/sacct", "label": "sacct"})
	write("projects.json", buildProjectsList(corpus.projects, corpus.nameEntries))
	// knowledge.json pins GET /api/v1/knowledge over the same corpus:
	// full Knowledge documents plus derived project/actors context,
	// newest-first. The rows are assembled by the production pure builder
	// (buildKnowledgeItems); only the context lookup is fixture-side.
	activityByID := make(map[string]map[string]any, len(corpus.activities))
	for _, a := range corpus.activities {
		activityByID[a.ID()] = a.Raw()
	}
	sessionByID := make(map[string]map[string]any, len(corpus.sessions))
	for _, s := range corpus.sessions {
		sessionByID[s.ID()] = s.Raw()
	}
	knowledgeRows := make([]knowledgeRow, 0, len(corpus.knowledge))
	for _, k := range corpus.knowledge {
		// Read-back semantics: an empty `about` Set is not stored by
		// TerminusDB, so the live response omits the key; the fixture must
		// do the same (see fixtureKnowledgeReadBackDoc).
		row := knowledgeRow{doc: fixtureKnowledgeReadBackDoc(k)}
		if a, ok := activityByID[k.DiscoveredIn()]; ok {
			row.activity = a
			if s, ok := sessionByID[str(a, "session")]; ok {
				row.session = s
			}
		}
		knowledgeRows = append(knowledgeRows, row)
	}
	write("knowledge.json", buildKnowledgeItems(knowledgeRows))
	write("timeline.json", WorkstreamData{Project: corpus.projects[0], Sessions: corpus.sessions, Activities: corpus.activities, Knowledge: corpus.knowledge})
	// workstream.md is the one non-JSON golden (byte-wise compare). The live
	// handler's "generated <RFC3339>" stamp is wall-clock; pin it to the fixed
	// fixture clock so regeneration is byte-identical (spec §3.3 fixed clock).
	md := regexp.MustCompile(`generated \S+`).ReplaceAllString(
		RenderWorkstream(corpus.projects[0], corpus.sessions, corpus.activities, corpus.knowledge),
		"generated "+now.Format(time.RFC3339))
	writeRaw("workstream.md", []byte(md))
	// The corpus carries ONE outcome-less activity (a3), so review.json
	// exercises the 5th finding kind, activity_without_outcome (spec §8
	// amendment); the fixed clock keeps the staleness check silent.
	write("review.json", ReviewFromDocs(corpus.projects, corpus.sessions, corpus.activities, corpus.knowledge, corpus.concepts, now, 7))
	// cluster.json pins GET /cluster?k=2 (spec §3.2): semantic clustering
	// over the corpus, the vector seam stubbed per §3.3's no-network rule —
	// clusterFixtureVectorHits mirrors the /api/search vector responses for
	// each document's own embedded text. k=2 (not the default 5) so the
	// fixture pins a meaningful multi-cluster split plus the boundary
	// tie-break; on 8 embedded nodes (Activity, Knowledge, Concept, Project
	// — migration 003 widened the coverage) the default k would collapse the
	// whole set into one component.
	nodeIDs := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}
	assignments, nClusters := BuildClusterAssignments(nodeIDs, clusterFixtureVectorHits(), 2)
	write("cluster.json", ClusterJSON{Assignments: assignments, K: 2,
		GeneratedAt: now.Format(time.RFC3339),
		Counts:      ClusterCounts{Nodes: len(assignments), Clusters: nClusters}})
	write("link.json", map[string]string{"result": "linked"})
	write("error-not-found.json", errorEnvelope("not_found", "Concept/missing not found"))
	write("error-bad-request.json", errorEnvelope("bad_request", "id parameter required"))
	write("error-unauthorized.json", errorEnvelope("unauthorized", "missing or invalid bearer token"))
	write("error-predicate-not-allowed.json", errorEnvelope("predicate_not_allowed", predErr.Error()))
}

// TestWriteFixtures regenerates the Desktop API conformance fixtures
// (spec §3.3). Run: AGLOG_WRITE_FIXTURES=1 go test ./internal/ -run TestWriteFixtures
func TestWriteFixtures(t *testing.T) {
	if os.Getenv("AGLOG_WRITE_FIXTURES") == "" {
		t.Skip("set AGLOG_WRITE_FIXTURES=1 to regenerate Desktop API fixtures")
	}
	dir := filepath.Join("..", "spec", "fixtures", "v1")
	writeFixturesTo(t, dir)
	t.Logf("fixtures written to %s", dir)
}

// TestFixtureDriftGuard enforces §8's same-commit fixture rule on every
// normal test run: render the fixture set into a temp dir and byte-compare
// each file against the committed spec/fixtures/v1. Never mutates the tree.
func TestFixtureDriftGuard(t *testing.T) {
	got := t.TempDir()
	writeFixturesTo(t, got)
	committed := filepath.Join("..", "spec", "fixtures", "v1")
	for _, name := range fixtureFiles {
		gotB, err := os.ReadFile(filepath.Join(got, name))
		if err != nil {
			t.Fatalf("render %s: %v", name, err)
		}
		wantB, err := os.ReadFile(filepath.Join(committed, name))
		if err != nil {
			t.Fatalf("read committed %s: %v (regenerate: AGLOG_WRITE_FIXTURES=1 go test ./internal/ -run TestWriteFixtures)", name, err)
		}
		if !bytes.Equal(gotB, wantB) {
			t.Errorf("%s drifted from the committed fixture (regenerate: AGLOG_WRITE_FIXTURES=1 go test ./internal/ -run TestWriteFixtures); first difference %s",
				name, firstDiff(gotB, wantB))
		}
	}
	// The committed directory must contain exactly the inventory — no stray
	// files, nothing missing.
	entries, err := os.ReadDir(committed)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			seen[e.Name()] = true
		}
	}
	for _, name := range fixtureFiles {
		if !seen[name] {
			t.Errorf("committed fixture %s missing from spec/fixtures/v1", name)
		}
		delete(seen, name)
	}
	for name := range seen {
		t.Errorf("stray file in spec/fixtures/v1: %s (not in the §3.3 inventory)", name)
	}
}

// TestTimelineFixtureLiveReadBackConformance is the /timeline counterpart of
// TestKnowledgeFixtureLiveReadBackConformance: seed the fixture corpus into a
// real database, read /timeline, and compare it to the committed golden. It
// catches the read-back mismatch the in-memory renderer cannot see:
// TerminusDB drops empty Sets, so the struct path must re-emit the required
// mentions/produced/related_to/about fields as [] — never null or omitted.
func TestTimelineFixtureLiveReadBackConformance(t *testing.T) {
	// Read the golden before setupCmdDB: that helper chdirs to a temp
	// directory, so the repo-relative fixture path must be resolved first.
	fixturePath := filepath.Join("..", "spec", "fixtures", "v1", "timeline.json")
	b, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read committed fixture: %v", err)
	}
	var want any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatalf("decode committed fixture: %v", err)
	}

	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedFixtureCorpus(t, c)
	ts := httptest.NewServer(BuildMux(c, ""))
	t.Cleanup(ts.Close)

	code, body := httpBody(t, ts.URL+"/api/v1/timeline?project=Project/xdmod")
	if code != http.StatusOK {
		t.Fatalf("GET /timeline: %d %s", code, body)
	}
	var got any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode live /timeline: %v\n%s", err, body)
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("live /timeline does not match %s:\nlive:\n%s\nfixture:\n%s",
			fixturePath, gotJSON, wantJSON)
	}
}

// firstDiff locates the first difference between two fixture files for the
// drift-guard failure hint.
func firstDiff(a, b []byte) string {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	line := 1 + bytes.Count(a[:min(i, len(a))], []byte{'\n'})
	switch {
	case i >= len(a) && i >= len(b):
		return fmt.Sprintf("at byte %d: files differ only in trailing bytes", i)
	case i >= len(a):
		return fmt.Sprintf("at byte %d (end of generated output); committed line %d continues: %q", i, line, lineAt(b, line))
	case i >= len(b):
		return fmt.Sprintf("at byte %d (end of committed fixture); generated line %d: %q", i, line, lineAt(a, line))
	default:
		return fmt.Sprintf("at byte %d; generated line %d: %q, committed: %q", i, line, lineAt(a, line), lineAt(b, line))
	}
}

func lineAt(b []byte, n int) string {
	lines := strings.Split(string(b), "\n")
	if n-1 < len(lines) {
		return lines[n-1]
	}
	return ""
}

// TestServeProjectsNamesHistory pins the /projects names-history shape
// (migration 005): every entry carries the materialized NameEntry — the
// PAST name with its validity interval — while `name` stays the live
// label. A project without history carries names: [] (an array, never
// null — the §3.2 Set hygiene).
func TestServeProjectsNamesHistory(t *testing.T) {
	ts := serveSetup(t)
	c := NewClient(LoadConfig())

	// Before any rename: the project's names history is an EMPTY array.
	code, body := httpBody(t, ts.URL+"/api/v1/projects")
	if code != 200 {
		t.Fatalf("projects: %d %s", code, body)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("want 1 project, got %d", len(list))
	}
	if _, ok := list[0]["names"].([]any); !ok {
		t.Fatalf("names must always be an array (possibly empty): %v", list[0])
	}

	// Rename, then the materialized history shows up.
	if err := CmdProject([]string{"rename", "--project", "serve-test", "--name", "Serve Test Prime"}); err != nil {
		t.Fatal(err)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/projects")
	if code != 200 {
		t.Fatalf("projects after rename: %d %s", code, body)
	}
	list = nil
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode projects after rename: %v", err)
	}
	if len(list) != 1 || list[0]["name"] != "Serve Test Prime" {
		t.Fatalf("the live label must be the renamed name: %v", list[0])
	}
	names, ok := list[0]["names"].([]any)
	if !ok || len(names) != 1 {
		t.Fatalf("the rename must surface ONE names entry: %v", list[0])
	}
	entry, _ := names[0].(map[string]any)
	if entry == nil || entry["name"] != "Serve Test" {
		t.Fatalf("the entry must carry the OLD name: %v", entry)
	}
	if entry["valid_from"] == nil || entry["valid_to"] == nil {
		t.Fatalf("the entry must carry the validity interval: %v", entry)
	}
	_ = c
}
