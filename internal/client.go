package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client is a minimal TerminusDB REST client. Only the operations aglog needs —
// no query language, no branches, no third-party deps.
type Client struct {
	cfg Config
	hc  *http.Client
}

func NewClient(cfg Config) *Client {
	// A trailing slash on the base URL would double every request path
	// (http://host//api/...); trim it once here.
	cfg.URL = strings.TrimSuffix(cfg.URL, "/")
	return &Client{cfg: cfg, hc: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) dbPath() string  { return "/api/db/" + c.cfg.Account + "/" + c.cfg.DB }
func (c *Client) docPath() string { return "/api/document/" + c.cfg.Account + "/" + c.cfg.DB }

// readJSON decodes exactly one JSON value with UseNumber, so numbers keep
// their literal form instead of being rounded through float64. The
// document API's sys:JSON values are arbitrary-precision JSON; a
// read-modify-write (GetOne → mutate → Replace) must preserve every digit.
// Trailing non-whitespace is rejected just like json.Unmarshal.
func readJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("invalid JSON: multiple values")
		}
		return err
	}
	return nil
}

// do issues one API call and returns the raw response body and status.
func (c *Client) do(method, path string, params url.Values, body any) ([]byte, int, error) {
	u := c.cfg.URL + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		return nil, 0, err
	}
	req.SetBasicAuth(c.cfg.User, c.cfg.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

func apiErr(action string, status int, body []byte) error {
	return fmt.Errorf("%s: HTTP %d: %s", action, status, truncate(string(body), 400))
}

// ErrDuplicateDocument wraps POST failures caused by an existing document id
// (the live shape, probed on 12.1.0-rc3: HTTP 400, api:error @type
// api:DocumentIdAlreadyExists). The Ensure* helpers match it with errors.Is
// to recognize a lost create race and recover via a single re-read.
var ErrDuplicateDocument = errors.New("duplicate document id")

// isDocIdAlreadyExists reports whether an error body is the documented
// duplicate-id failure. Parsed structurally, not by message text: only the
// api:error @type field decides.
func isDocIdAlreadyExists(data []byte) bool {
	var e struct {
		Error struct {
			Type string `json:"@type"`
		} `json:"api:error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return false
	}
	return e.Error.Type == "api:DocumentIdAlreadyExists"
}

// Ping reports whether the TerminusDB server answers.
func (c *Client) Ping() bool {
	_, status, err := c.do("GET", "/api/info", nil, nil)
	return err == nil && status == 200
}

// DBExists reports whether the configured database exists.
func (c *Client) DBExists() (bool, error) {
	_, status, err := c.do("GET", c.dbPath(), url.Values{"verbose": {"true"}}, nil)
	if err != nil {
		return false, err
	}
	return status == 200, nil
}

// CreateDB creates the database; nil if it already exists.
func (c *Client) CreateDB(label, comment string) error {
	if ok, err := c.DBExists(); err != nil {
		return err
	} else if ok {
		return nil
	}
	body := map[string]any{"label": label, "comment": comment, "schema": true}
	data, status, err := c.do("POST", c.dbPath(), nil, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return apiErr("create db "+c.dbPath(), status, data)
	}
	return nil
}

// DeleteDB removes the database (used by tests and rollbacks).
func (c *Client) DeleteDB() error {
	data, status, err := c.do("DELETE", c.dbPath(), nil, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return apiErr("delete db "+c.dbPath(), status, data)
	}
	return nil
}

// ApplySchema applies the schema documents (the @context plus the classes) to
// the schema graph. Idempotent: existing documents are PUT (full replacement),
// missing ones POSTed. TerminusDB v12 rejects POST+overwrite on the schema
// graph (DocumentIdAlreadyExists) and PUT 404s on missing docs — create is
// POST, update is PUT (schema CRUD docs); the split is computed client-side
// from the current schema. The @context document is the exception: it exists
// from CreateDB on, and rc3 rejects POSTing it outright ("Inserting contexts
// is not allowed without a 'full replace'"), so it always routes through the
// PUT replacement when present.
func (c *Client) ApplySchema(docs []map[string]any) error {
	existing, err := c.ListSchema()
	if err != nil {
		return err
	}
	have := map[string]bool{}
	haveContext := false
	for _, d := range existing {
		switch typeOf(d) {
		case "Class":
			have[idOf(d)] = true
		case "@context":
			haveContext = true
		}
	}
	params := url.Values{
		"graph_type": {"schema"},
		"author":     {"aglog"},
		"message":    {"apply agentlog schema"},
	}
	var create, replace []map[string]any
	for _, d := range docs {
		if typeOf(d) == "@context" {
			if haveContext {
				replace = append(replace, d)
			} else {
				create = append(create, d)
			}
			continue
		}
		if have[idOf(d)] {
			replace = append(replace, d)
		} else {
			create = append(create, d)
		}
	}
	if len(create) > 0 {
		data, status, err := c.do("POST", c.docPath(), params, create)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return apiErr("apply schema (create)", status, data)
		}
	}
	if len(replace) > 0 {
		data, status, err := c.do("PUT", c.docPath(), params, replace)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return apiErr("apply schema (replace)", status, data)
		}
	}
	return nil
}

// putSchemaClassDocs replaces existing schema class documents in ONE commit
// (full-replacement PUT — the ApplySchema update path) with the caller's
// commit message. PUT 404s on missing docs, so callers state-check first
// (migration 003: the commit message is the migration's provenance in the
// commit log, and the schema commit itself is the embedding backfill —
// see migration003).
func (c *Client) putSchemaClassDocs(docs []map[string]any, message string) error {
	if len(docs) == 0 {
		return nil
	}
	params := url.Values{
		"graph_type": {"schema"},
		"author":     {"aglog"},
		"message":    {message},
	}
	data, status, err := c.do("PUT", c.docPath(), params, docs)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return apiErr("put schema class docs", status, data)
	}
	return nil
}

// Post inserts instance documents and returns the created ids.
func (c *Client) Post(docs []map[string]any, author, message string, overwrite bool) ([]string, error) {
	params := url.Values{"author": {author}, "message": {message}}
	if overwrite {
		params.Set("overwrite", "true")
	}
	data, status, err := c.do("POST", c.docPath(), params, docs)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		err := apiErr("post documents", status, data)
		if isDocIdAlreadyExists(data) {
			return nil, fmt.Errorf("%w: %v", ErrDuplicateDocument, err)
		}
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, fmt.Errorf("decode ids: %w; body: %s", err, truncate(string(data), 300))
	}
	for i, id := range ids {
		ids[i] = trimBase(id)
	}
	return ids, nil
}

// trimBase strips the document @base prefix (terminusdb:///data/) that
// TerminusDB v12 returns in created ids, so callers work with bare
// relative ids (Agent/hermes) everywhere.
func trimBase(id string) string {
	const docBase = "terminusdb:///data/"
	return strings.TrimPrefix(id, docBase)
}

// docPathRef returns the document API path, optionally pinned to a
// commit-addressed ref. Verified live on 12.1.0-rc3 (M2.12 probe): the
// /api/document ?ref= query parameter is SILENTLY IGNORED (head state
// returned, HTTP 200) — the versioned-read capability is the path form
// /api/document/{account}/{db}/local/commit/{commit-id}, which works for
// both ?id= (single-document) and ?type= (list) reads. ref is the
// branchspec tail: "" (head) or "local/commit/<commit-id>".
func (c *Client) docPathRef(ref string) string {
	if ref == "" {
		return c.docPath()
	}
	return c.docPath() + "/local/commit/" + ref
}

// ListAt returns all instance documents of one type, pinned to ref
// ("" = head).
func (c *Client) ListAt(docType, ref string) ([]map[string]any, error) {
	// unfold=true: class references still serialize as ids, but sys:JSON
	// properties (migration 007) must come back as their JSON value — with
	// unfold=false the engine returns the content-addressed storage IRI
	// instead, so a read→modify→Replace would write the IRI string back.
	params := url.Values{"type": {docType}, "as_list": {"true"}, "unfold": {"true"}}
	data, status, err := c.do("GET", c.docPathRef(ref), params, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("list "+docType, status, data)
	}
	var docs []map[string]any
	if err := readJSON(data, &docs); err != nil {
		return nil, fmt.Errorf("decode list %s: %w; body: %s", docType, err, truncate(string(data), 300))
	}
	return docs, nil
}

// List returns all instance documents of one type (head).
func (c *Client) List(docType string) ([]map[string]any, error) {
	return c.ListAt(docType, "")
}

// ListAllDocs returns EVERY instance document (all @types): as_list with
// unfold=true (references stay id strings; sys:JSON properties are
// unfolded). rc3 silently ignores
// unknown GET params, so callers filtering by @type must sanity-check the
// returned @types client-side — this method applies no filter at all.
func (c *Client) ListAllDocs() ([]map[string]any, error) {
	params := url.Values{"as_list": {"true"}, "unfold": {"true"}}
	data, status, err := c.do("GET", c.docPath(), params, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("list all docs", status, data)
	}
	var docs []map[string]any
	if err := readJSON(data, &docs); err != nil {
		return nil, fmt.Errorf("decode all docs: %w; body: %s", err, truncate(string(data), 300))
	}
	return docs, nil
}

// GetOneAt fetches a single document by id, pinned to ref ("" = head);
// found=false when absent (at that ref — a document created after ref
// is simply not there yet).
func (c *Client) GetOneAt(id, ref string) (map[string]any, bool, error) {
	// unfold=true so sys:JSON properties (migration 007) round-trip as
	// their JSON value; class references remain ids.
	params := url.Values{"id": {id}, "as_list": {"true"}, "unfold": {"true"}}
	data, status, err := c.do("GET", c.docPathRef(ref), params, nil)
	if err != nil {
		return nil, false, err
	}
	if status < 200 || status >= 300 {
		return nil, false, apiErr("get "+id, status, data)
	}
	var docs []map[string]any
	if err := readJSON(data, &docs); err != nil {
		return nil, false, fmt.Errorf("decode %s: %w; body: %s", id, err, truncate(string(data), 300))
	}
	if len(docs) == 0 {
		return nil, false, nil
	}
	return docs[0], true, nil
}

// GetOne fetches a single document by id at head; found=false when absent.
func (c *Client) GetOne(id string) (map[string]any, bool, error) {
	return c.GetOneAt(id, "")
}

// Replace PUTs a full replacement document (fetch first — PUT replaces wholesale).
func (c *Client) Replace(doc map[string]any, author, message string) error {
	params := url.Values{"author": {author}, "message": {message}}
	data, status, err := c.do("PUT", c.docPath(), params, doc)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return apiErr("replace "+str(doc, "@id"), status, data)
	}
	return nil
}

// ListSchema returns the schema graph documents.
func (c *Client) ListSchema() ([]map[string]any, error) {
	params := url.Values{"graph_type": {"schema"}, "as_list": {"true"}}
	data, status, err := c.do("GET", c.docPath(), params, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("list schema", status, data)
	}
	var docs []map[string]any
	if err := readJSON(data, &docs); err != nil {
		return nil, err
	}
	return docs, nil
}

// --- WOQL query plumbing ---

// Woql runs a WOQL query (JSON AST per the WOQL class reference) against the
// configured database and returns the solution bindings. Wire shape: POST
// /api/woql/{account}/{db} with {"query": <AST>}; the response is an
// api:WoqlResponse envelope whose "bindings" array holds one object per
// solution (node values as bare ids, literals as {"@type","@value"} pairs).
func (c *Client) Woql(query map[string]any) ([]map[string]any, error) {
	return c.woqlPost("/api/woql/"+c.cfg.Account+"/"+c.cfg.DB, query)
}

// WoqlAt runs a WOQL query pinned to a commit-addressed or branch path —
// the pinning plumbing for repeatable reads (WOQL howto: replace
// local/branch/main with local/commit/<id> in the path). ref is the
// branchspec tail: "local/branch/main" or "local/commit/<commit-id>".
func (c *Client) WoqlAt(query map[string]any, ref string) ([]map[string]any, error) {
	return c.woqlPost("/api/woql/"+c.cfg.Account+"/"+c.cfg.DB+"/"+ref, query)
}

// woqlPost issues one /api/woql request and decodes the bindings envelope.
func (c *Client) woqlPost(path string, query map[string]any) ([]map[string]any, error) {
	data, status, err := c.do("POST", path, nil, map[string]any{"query": query})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("woql query", status, data)
	}
	var resp struct {
		Bindings []map[string]any `json:"bindings"`
	}
	if err := readJSON(data, &resp); err != nil {
		return nil, fmt.Errorf("decode woql response: %w; body: %s", err, truncate(string(data), 300))
	}
	return resp.Bindings, nil
}

// WOQL AST builders (WOQL class reference: NodeValue/Value tagged unions;
// Triple/And/Or/ReadDocument/Greater). Only the shapes aglog needs.

func woqlNodeVar(v string) map[string]any   { return map[string]any{"@type": "NodeValue", "variable": v} }
func woqlNodeConst(n string) map[string]any { return map[string]any{"@type": "NodeValue", "node": n} }
func woqlValueVar(v string) map[string]any  { return map[string]any{"@type": "Value", "variable": v} }
func woqlValueNode(n string) map[string]any { return map[string]any{"@type": "Value", "node": n} }

// woqlTriple builds a Triple edge pattern.
func woqlTriple(subject, predicate, object map[string]any) map[string]any {
	return map[string]any{"@type": "Triple", "subject": subject, "predicate": predicate, "object": object}
}

// woqlAnd / woqlOr combine subqueries.
func woqlAnd(conds ...map[string]any) map[string]any {
	return map[string]any{"@type": "And", "and": conds}
}
func woqlOr(conds ...map[string]any) map[string]any {
	return map[string]any{"@type": "Or", "or": conds}
}

// woqlPath builds a transitive-closure edge pattern: Path(subject, pattern,
// object) binds every object reachable by following `pattern` from the
// bound subject. PathPlus requires at least one hop; PathOr alternates
// predicates; PathPredicate is one edge. WOQL's Path is cycle-safe (a node
// already on the walk is not re-entered), so an unbounded transitive
// closure cannot loop on reference cycles.
func woqlPath(subject, pattern, object map[string]any) map[string]any {
	return map[string]any{"@type": "Path", "subject": subject, "pattern": pattern, "object": object}
}

func woqlPathPredicate(predicate string) map[string]any {
	return map[string]any{"@type": "PathPredicate", "predicate": predicate}
}

func woqlPathOr(patterns ...map[string]any) map[string]any {
	return map[string]any{"@type": "PathOr", "or": patterns}
}

func woqlPathPlus(pattern map[string]any) map[string]any {
	return map[string]any{"@type": "PathPlus", "plus": pattern}
}

// woqlMember builds a Member list-membership pattern: member is generated
// from (or tested against) list. The graph closure resolver uses it to
// filter the main graph query to the resolved id set — a set membership
// test, not a path walk.
func woqlMember(member, list map[string]any) map[string]any {
	return map[string]any{"@type": "Member", "member": member, "list": list}
}

// woqlValueList builds a Value list literal from Value constants.
func woqlValueList(values ...map[string]any) map[string]any {
	return map[string]any{"@type": "Value", "list": values}
}

// woqlNodeValueList builds a Value list literal of node ids — the list form
// Member accepts for node-valued elements (probed live: Value/node items;
// plain strings are rejected as malformed WOQL JSON-LD).
func woqlNodeValueList(ids []string) map[string]any {
	values := make([]map[string]any, len(ids))
	for i, id := range ids {
		values[i] = woqlValueNode(id)
	}
	return woqlValueList(values...)
}

// woqlNot negates a subquery (WOQL class reference: Not succeeds when its
// sub-query fails and provides no solution bindings — safe inside a
// conjunction over already-bound variables).
func woqlNot(query map[string]any) map[string]any {
	return map[string]any{"@type": "Not", "query": query}
}

// --- WOQL update plumbing (atomic link mutations, plan Task 18d) ---

// WoqlUpdate runs one WOQL update query (AddTriple/DeleteTriple verbs) as a
// single server-side transaction and commits it with author/message. Wire
// shape: POST /api/woql/{account}/{db} with {"query": <AST>,
// "commit_info": {"author", "message"}} — the same fields the client SDKs
// pass through client.query(); probed live: /api/log shows both. TerminusDB
// serializes write transactions (the response carries a
// transaction_retry_count), so one request is one atomic mutation even under
// concurrent callers.
func (c *Client) WoqlUpdate(query map[string]any, author, message string) error {
	_, err := c.WoqlUpdateCounted(query, author, message)
	return err
}

// WoqlUpdateCounted is WoqlUpdate plus the transaction's insert count — the
// conditional-replace conflict signal (plan Task 18j). Probed live on
// 12.1.0-rc3: a transaction whose query has ZERO solutions commits nothing
// and still answers HTTP 200 with "inserts": 0 and empty bindings, while a
// firing branch always inserts its AddTriple — so zero inserts means
// "nothing was written" (the update is all-or-nothing), which for the
// Or(swap-on-matched-old, guarded-add) field replace is exactly the
// concurrent-writer-won case.
func (c *Client) WoqlUpdateCounted(query map[string]any, author, message string) (int, error) {
	data, status, err := c.do("POST", "/api/woql/"+c.cfg.Account+"/"+c.cfg.DB, nil,
		map[string]any{"query": query, "commit_info": map[string]any{"author": author, "message": message}})
	if err != nil {
		return 0, err
	}
	if status < 200 || status >= 300 {
		return 0, apiErr("woql update", status, data)
	}
	var resp struct {
		Inserts int `json:"inserts"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, fmt.Errorf("decode woql update response: %w; body: %s", err, truncate(string(data), 300))
	}
	return resp.Inserts, nil
}

// woqlAddTriple builds the AddTriple update verb — the atomic edge-add
// primitive. Probed on 12.1.0-rc3: the WOQL class reference's AddLink/
// DeleteLink AST shapes are rejected ("Not well formed WOQL JSON-LD");
// AddTriple/DeleteTriple with Value objects are the accepted shapes. The
// graph store dedupes Set edges (a duplicate AddTriple returns inserts:0,
// no error) and schema-checks per transaction (a nonexistent object fails
// with api:WOQLSchemaCheckFailure; a second value on a single-cardinality
// property fails with instance_has_wrong_cardinality). object is the
// explicit value form — a document id (woqlValueNode) or a typed literal
// (woqlLiteral, probed live: DataValue with an explicit xsd:string is
// accepted in the AddTriple object position).
func woqlAddTriple(subject, predicate string, object map[string]any) map[string]any {
	return map[string]any{"@type": "AddTriple",
		"subject":   woqlNodeConst(subject),
		"predicate": woqlNodeConst(predicate),
		"object":    object}
}

// woqlDeleteTriple builds the DeleteTriple update verb. object may be a
// constant (woqlValueNode) or a variable (woqlValueVar) bound by an earlier
// conjunct. Deleting an absent edge is a no-op (deletes:0), not an error.
func woqlDeleteTriple(subject, predicate string, object map[string]any) map[string]any {
	return map[string]any{"@type": "DeleteTriple",
		"subject":   woqlNodeConst(subject),
		"predicate": woqlNodeConst(predicate),
		"object":    object}
}

// woqlAddTripleVar builds an AddTriple whose SUBJECT is a NodeValue
// variable — the set-at-a-time re-homing form: a read conjunct binds the
// variable per solution and the update fires under each binding (probed
// live on 12.1.0-rc5: re-homing every session of one project in a single
// transaction, deletes/inserts per binding).
func woqlAddTripleVar(subject map[string]any, predicate string, object map[string]any) map[string]any {
	return map[string]any{"@type": "AddTriple",
		"subject":   subject,
		"predicate": woqlNodeConst(predicate),
		"object":    object}
}

// woqlDeleteTripleVar is woqlAddTripleVar's delete counterpart.
func woqlDeleteTripleVar(subject map[string]any, predicate string, object map[string]any) map[string]any {
	return map[string]any{"@type": "DeleteTriple",
		"subject":   subject,
		"predicate": woqlNodeConst(predicate),
		"object":    object}
}

// woqlDateTime builds a typed xsd:dateTime literal constant — the
// object-position value for dateTime-valued fields (probed live: the
// woqlLiteral xsd:string form, dateTime twin).
func woqlDateTime(s string) map[string]any { return woqlDataValue("xsd:dateTime", s) }

func woqlDataVar(v string) map[string]any { return map[string]any{"@type": "DataValue", "variable": v} }

// woqlDataValue builds a DataValue constant with an explicit XSD type — the
// typed form comparisons require (an untyped string never filters).
func woqlDataValue(typ, value string) map[string]any {
	return map[string]any{"@type": "DataValue", "data": map[string]any{"@type": typ, "@value": value}}
}

// woqlLiteral builds a typed string literal constant — the object-position
// value for literal-valued fields (Repository.remote/path, Artifact.commit).
// Probed live on 12.1.0-rc3: Triple (as a constant filter), DeleteTriple and
// AddTriple all accept DataValue with an explicit xsd:string; an untyped
// string never matches a stored literal.
func woqlLiteral(s string) map[string]any { return woqlDataValue("xsd:string", s) }

// woqlGte / woqlEquals build the comparison primitives (natural ordering on
// typed values; Equals unifies, so it also binds variables to constants).
func woqlGte(left, right map[string]any) map[string]any {
	return map[string]any{"@type": "Gte", "left": left, "right": right}
}
func woqlEquals(left, right map[string]any) map[string]any {
	return map[string]any{"@type": "Equals", "left": left, "right": right}
}

// woqlNodeString decodes a NodeValue binding (bare id string).
func woqlNodeString(v any) string {
	s, _ := v.(string)
	return s
}

// woqlLiteralString decodes a literal binding ({"@type","@value"} pair).
func woqlLiteralString(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	return str(m, "@value")
}

// woqlDocBranch builds one document-type branch: every <class> document
// (variable "D"), narrowed by conds, with the full document bound to "Doc"
// via ReadDocument. conds may bind join variables ("S", "A").
func woqlDocBranch(class string, conds ...map[string]any) map[string]any {
	isa := woqlTriple(woqlNodeVar("D"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:"+class))
	read := map[string]any{"@type": "ReadDocument",
		"identifier": woqlNodeVar("D"), "document": woqlValueVar("Doc")}
	conds = append([]map[string]any{isa}, conds...)
	return woqlAnd(append(conds, read)...)
}

// woqlAtAfter is the pushed-down days filter: the document's "at" must be
// >= cutoff (Gte, matching activitiesAfter/knowledgeAfter), compared as
// xsd:dateTime (the literal must be typed — an untyped string silently
// never filters).
func woqlAtAfter(cutoff string) map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("D"), woqlNodeConst("at"), woqlValueVar("At")),
		map[string]any{"@type": "Gte",
			"left": map[string]any{"@type": "DataValue", "variable": "At"},
			"right": map[string]any{"@type": "DataValue",
				"data": map[string]any{"@type": "xsd:dateTime", "@value": cutoff}}},
	)
}

// woqlBindingsAt runs a pattern query pinned to ref ("" = head) and returns
// the raw solution bindings. ref is a commit id; the commit-addressed path
// form (local/commit/<id>) is the versioned-read capability.
func (c *Client) woqlBindingsAt(query map[string]any, ref string) ([]map[string]any, error) {
	if ref == "" {
		return c.Woql(query)
	}
	return c.WoqlAt(query, "local/commit/"+ref)
}

// woqlDocsAt runs a pattern query pinned to ref ("" = head) and returns
// the full documents bound to "Doc", deduplicated by @id (branches are
// written to yield one solution per document; the dedupe keeps the
// output contract intact regardless).
func (c *Client) woqlDocsAt(query map[string]any, ref string) ([]map[string]any, error) {
	bindings, err := c.woqlBindingsAt(query, ref)
	if err != nil {
		return nil, err
	}
	return woqlDocsFromBindings(bindings), nil
}

// woqlDocsFromBindings extracts the full documents bound to "Doc" from
// solution bindings, deduplicated by @id. Split out so the graph fetch can
// run its main query through the same injected query seam as the closure
// probes (snapshot/query-count tests) without a second decode path.
func woqlDocsFromBindings(bindings []map[string]any) []map[string]any {
	docs := make([]map[string]any, 0, len(bindings))
	seen := map[string]bool{}
	for _, b := range bindings {
		d, ok := b["Doc"].(map[string]any)
		if !ok {
			continue
		}
		if seen[idOf(d)] {
			continue
		}
		seen[idOf(d)] = true
		docs = append(docs, d)
	}
	return docs
}

// woqlDocs runs a pattern query at head and returns the full documents
// bound to "Doc", deduplicated by @id.
func (c *Client) woqlDocs(query map[string]any) ([]map[string]any, error) {
	return c.woqlDocsAt(query, "")
}

// --- native schema-migration plumbing (Task 18g) ---

// MigrationDryRun asks the engine what one migration's operations would do
// (POST /api/migration?dry_run=true&verbose=true): the instance/schema
// operation counts plus the COMPLETE post-migration schema. Writes nothing.
// Wire shape verified live on 12.1.0-rc3 against the review probe artifacts.
func (c *Client) MigrationDryRun(ops []map[string]any) (MigrationDryRun, error) {
	// author/message are required even for dry-runs (the engine validates
	// the request shape before simulating — probed on rc3).
	body := map[string]any{"operations": ops, "author": "aglog",
		"message": "migration dry-run (writes nothing)"}
	params := url.Values{"dry_run": {"true"}, "verbose": {"true"}}
	data, status, err := c.do("POST", "/api/migration/"+c.cfg.Account+"/"+c.cfg.DB, params, body)
	if err != nil {
		return MigrationDryRun{}, err
	}
	if status < 200 || status >= 300 {
		return MigrationDryRun{}, apiErr("migration dry-run", status, data)
	}
	var resp struct {
		InstanceOperations int              `json:"instance_operations"`
		SchemaOperations   int              `json:"schema_operations"`
		Schema             []map[string]any `json:"schema"`
	}
	if err := readJSON(data, &resp); err != nil {
		return MigrationDryRun{}, fmt.Errorf("decode migration dry-run: %w; body: %s", err, truncate(string(data), 300))
	}
	return MigrationDryRun{InstanceOperations: resp.InstanceOperations,
		SchemaOperations: resp.SchemaOperations, PostSchema: resp.Schema}, nil
}

// ApplyMigration lands one migration's native operations in a single atomic
// commit (POST /api/migration) — the engine records the operation list in
// the ValidCommit (migration field), so the commit log is the native ledger.
func (c *Client) ApplyMigration(ops []map[string]any, author, message string) error {
	body := map[string]any{"operations": ops, "author": author, "message": message}
	data, status, err := c.do("POST", "/api/migration/"+c.cfg.Account+"/"+c.cfg.DB, nil, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return apiErr("apply migration", status, data)
	}
	return nil
}

// schemaClassIDs reports which classes the schema graph currently defines.
func (c *Client) schemaClassIDs() (map[string]bool, error) {
	docs, err := c.ListSchema()
	if err != nil {
		return nil, err
	}
	classes := map[string]bool{}
	for _, d := range docs {
		if typeOf(d) == "Class" {
			classes[idOf(d)] = true
		}
	}
	return classes, nil
}

// ensureMigrationRecordClass creates the MigrationRecord class when absent —
// a pure schema addition (no data transform), so the document API accepts it
// without allow_destructive_migration. The first migration bootstraps the
// class this way; init's ApplySchema also carries it.
func (c *Client) ensureMigrationRecordClass() error {
	classes, err := c.schemaClassIDs()
	if err != nil {
		return err
	}
	if classes["MigrationRecord"] {
		return nil
	}
	for _, d := range SchemaDocs() {
		if idOf(d) == "MigrationRecord" {
			params := url.Values{"graph_type": {"schema"}, "author": {"aglog"},
				"message": {"ensure MigrationRecord class"}}
			data, status, err := c.do("POST", c.docPath(), params, []map[string]any{d})
			if err != nil {
				return err
			}
			if status < 200 || status >= 300 {
				return apiErr("ensure MigrationRecord class", status, data)
			}
			return nil
		}
	}
	return errors.New("MigrationRecord class missing from SchemaDocs")
}

// listAsAt fetches one document type, pinned to ref ("" = head), and
// parses it into the typed model.
func listAsAt[T Document](c *Client, docType string, parse func(map[string]any) T, ref string) ([]T, error) {
	raw, err := c.ListAt(docType, ref)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(raw))
	for _, r := range raw {
		out = append(out, parse(r))
	}
	return out, nil
}

// listAs fetches one document type at head and parses it into the typed model.
func listAs[T Document](c *Client, docType string, parse func(map[string]any) T) ([]T, error) {
	return listAsAt(c, docType, parse, "")
}

// Actors returns every Actor document, parsed into the typed model.
func (c *Client) Actors() ([]Actor, error) { return listAs(c, "Actor", parseActor) }

// ProjectsAt returns every Project document at ref ("" = head), parsed
// into the typed model.
func (c *Client) ProjectsAt(ref string) ([]Project, error) {
	return listAsAt(c, "Project", parseProject, ref)
}

// Projects returns every Project document, parsed into the typed model.
func (c *Client) Projects() ([]Project, error) { return c.ProjectsAt("") }

// NameEntriesAt returns every NameEntry document at ref ("" = head),
// parsed into the typed model — the materialized identity history of the
// projects. Databases without the class (pre-005 schemas) answer an empty
// listing (the MigrationRecord precedent, probed).
func (c *Client) NameEntriesAt(ref string) ([]NameEntry, error) {
	return listAsAt(c, "NameEntry", parseNameEntry, ref)
}

// NameEntries returns every NameEntry document, parsed into the typed model.
func (c *Client) NameEntries() ([]NameEntry, error) { return c.NameEntriesAt("") }

// IdentityEntriesAt returns every IdentityEntry document at ref ("" = head),
// parsed into the typed model — the materialized identity handles of the
// actors (migration 006). Databases without the class (pre-006 schemas)
// answer an empty listing (the MigrationRecord/NameEntry precedent,
// probed).
func (c *Client) IdentityEntriesAt(ref string) ([]IdentityEntry, error) {
	return listAsAt(c, "IdentityEntry", parseIdentityEntry, ref)
}

// IdentityEntries returns every IdentityEntry document, parsed into the
// typed model.
func (c *Client) IdentityEntries() ([]IdentityEntry, error) { return c.IdentityEntriesAt("") }

// Sessions returns every Session document, parsed into the typed model.
func (c *Client) Sessions() ([]Session, error) { return listAs(c, "Session", parseSession) }

// Activities returns every Activity document, parsed into the typed model.
func (c *Client) Activities() ([]Activity, error) { return listAs(c, "Activity", parseActivity) }

// KnowledgeDocs returns every Knowledge document, parsed into the typed model.
func (c *Client) KnowledgeDocs() ([]Knowledge, error) { return listAs(c, "Knowledge", parseKnowledge) }

// Concepts returns every Concept document, parsed into the typed model.
func (c *Client) Concepts() ([]Concept, error) { return listAs(c, "Concept", parseConcept) }

// Artifacts returns every Artifact document, parsed into the typed model.
func (c *Client) Artifacts() ([]Artifact, error) { return listAs(c, "Artifact", parseArtifact) }

// --- migration 008 typed lists ---------------------------------------------

// ProvidersAt returns every Provider document at ref ("" = head).
func (c *Client) ProvidersAt(ref string) ([]Provider, error) {
	return listAsAt(c, "Provider", parseProvider, ref)
}

// Providers returns every Provider document, parsed into the typed model.
func (c *Client) Providers() ([]Provider, error) { return c.ProvidersAt("") }

// ModelsAt returns every Model document at ref ("" = head).
func (c *Client) ModelsAt(ref string) ([]Model, error) {
	return listAsAt(c, "Model", parseModel, ref)
}

// Models returns every Model document, parsed into the typed model.
func (c *Client) Models() ([]Model, error) { return c.ModelsAt("") }

// ModelUsagesAt returns every ModelUsage document at ref ("" = head).
func (c *Client) ModelUsagesAt(ref string) ([]ModelUsage, error) {
	return listAsAt(c, "ModelUsage", parseModelUsage, ref)
}

// ModelUsages returns every ModelUsage document, parsed into the typed model.
func (c *Client) ModelUsages() ([]ModelUsage, error) { return c.ModelUsagesAt("") }

// AgentHarnessesAt returns every AgentHarness document at ref ("" = head).
func (c *Client) AgentHarnessesAt(ref string) ([]AgentHarness, error) {
	return listAsAt(c, "AgentHarness", parseAgentHarness, ref)
}

// AgentHarnesses returns every AgentHarness document, parsed into the typed
// model.
func (c *Client) AgentHarnesses() ([]AgentHarness, error) { return c.AgentHarnessesAt("") }

// --- /api/search plumbing ---

// Search modes understood by /api/search (hybrid combines vector and fts).
const (
	SearchHybrid = "hybrid"
	SearchFTS    = "fts"
	SearchVector = "vector"
)

// SearchHit is one ranked /api/search result: the document id (percent-
// decoded on return) and the hit's distance. Distance semantics are
// mode-dependent — there is no fixed cosine scale here (an earlier "0 =
// identical, 0.5 unrelated, 1 opposite" comment did not match observed
// rc3 behavior). Hybrid hits carry an RRF-combination distance (observed:
// 0.0 for the hit ranked first by both fts and vector, ~0.50–0.52 for
// vector-only hits; the raw per-mode distances ride in nested "vector"/
// "fts" fields this struct does not parse), and fts hits a match-score-
// derived distance (observed 0.28 for a partial-phrase match). Values are
// comparable only within one mode's result set; aglog's only consumer uses
// them as ContextReport's search-path ranking tiebreak.
type SearchHit struct {
	ID       string  `json:"id"`
	Distance float64 `json:"distance"`
}

// Search runs /api/search against the configured database (TerminusDB 12.1
// hybrid search). Wire shape: POST /api/search/{account}/{db} with a JSON
// body {"q","mode","count","doc_type"}; the response is a JSON array of
// hits ordered nearest first. Any HTTP error is returned verbatim — callers
// decide whether to fall back.
func (c *Client) Search(q, mode string, docTypes []string, count int) ([]SearchHit, error) {
	body := map[string]any{"q": q, "mode": mode}
	if count > 0 {
		body["count"] = count
	}
	if len(docTypes) > 0 {
		body["doc_type"] = docTypes
	}
	data, status, err := c.do("POST", "/api/search/"+c.cfg.Account+"/"+c.cfg.DB, nil, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("search", status, data)
	}
	var hits []SearchHit
	if err := json.Unmarshal(data, &hits); err != nil {
		return nil, fmt.Errorf("decode search response: %w; body: %s", err, truncate(string(data), 300))
	}
	for i, h := range hits {
		if u, uerr := url.PathUnescape(h.ID); uerr == nil {
			hits[i].ID = u
		}
	}
	return hits, nil
}

// Embeddings fetches the STORED embedding vectors for one document type in
// bulk, via the vectorlink plugin endpoint
// (GET /api/plugin/search-embeddings/<account>/<db>?doc_type=<T>). Wire
// shape on 12.1.0-rc3 as answered to this client (no Accept header): a
// single JSON object {"doc_embeddings": {"<doc id>": [floats, ...]}, ...}
// — one vector per document, keyed by the short aglog id ("Activity/…").
// These are the exact vectors the index serves /api/search from; fetching
// them in bulk lets callers compute distances locally instead of paying one
// embed-backed search per node (each search re-embeds its query text and
// cost a measured ~0.55s against the live database — ~54s for the ~99
// embedded docs there, versus well under a second for two bulk fetches).
func (c *Client) Embeddings(docType string) (map[string][]float64, error) {
	path := "/api/plugin/search-embeddings/" + c.cfg.Account + "/" + c.cfg.DB + "?doc_type=" + docType
	data, status, err := c.do("GET", path, nil, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		if isSearchNotIndexed(data) {
			return nil, fmt.Errorf("embeddings: %w: HTTP %d: %s", ErrNotIndexed, status, truncate(string(data), 200))
		}
		if isVectorlinkNotConfigured(data) {
			return nil, fmt.Errorf("embeddings: %w: HTTP %d: %s", ErrVectorlinkNotConfigured, status, truncate(string(data), 200))
		}
		return nil, apiErr("embeddings", status, data)
	}
	var e struct {
		DocEmbeddings map[string][]float64 `json:"doc_embeddings"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("decode embeddings response: %w; body: %s", err, truncate(string(data), 300))
	}
	return e.DocEmbeddings, nil
}

// ErrNotIndexed marks the plugin's TRANSIENT not-yet answer (HTTP 404,
// api:SearchNotIndexed): the vector stack exists but this database's index
// has not caught up — callers poll, they do not give up. Structural check
// on the api:error @type field, never message text.
var ErrNotIndexed = errors.New("data product not indexed yet (indexing in progress)")

// ErrVectorlinkNotConfigured marks the server-class answer (HTTP 400,
// api:VectorlinkEndpointNotConfigured, probed live on a backend=none
// container): this TerminusDB runs WITHOUT the vector stack, so stored
// vectors cannot exist on it at all — neither polling nor failing helps;
// callers complete with the documented residual (the engine indexes
// existing documents on first search once a vector stack serves the DB).
var ErrVectorlinkNotConfigured = errors.New("vectorlink endpoint is not configured (server runs without the vector stack)")

// isVectorlinkNotConfigured reports whether an error body is the
// backend=none answer. Parsed structurally, not by message text.
func isVectorlinkNotConfigured(data []byte) bool {
	var e struct {
		Error struct {
			Type string `json:"@type"`
		} `json:"api:error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return false
	}
	return e.Error.Type == "api:VectorlinkEndpointNotConfigured"
}

// isSearchNotIndexed reports whether an error body is the documented
// indexing-in-progress answer. Parsed structurally, not by message text.
func isSearchNotIndexed(data []byte) bool {
	var e struct {
		Error struct {
			Type string `json:"@type"`
		} `json:"api:error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return false
	}
	return e.Error.Type == "api:SearchNotIndexed"
}

// Log returns the commit list (GET /api/log/{account}/{db}), newest-first.
// count > 0 passes the server-side ?count=N limit (verified live on
// 12.1.0-rc3: `count` is honored, `limit` is ignored — the repo-wide
// caution that rc3 silently ignores unknown GET parameters applies here
// too, so the working parameter name is pinned in this comment and the
// call). count=0 fetches the full history. Each entry carries identifier
// (the commit id usable as a ref), timestamp (unix seconds), author and
// message.
func (c *Client) Log(count int) ([]Commit, error) {
	path := "/api/log/" + c.cfg.Account + "/" + c.cfg.DB
	var params url.Values
	if count > 0 {
		params = url.Values{"count": {strconv.Itoa(count)}}
	}
	data, status, err := c.do("GET", path, params, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiErr("log", status, data)
	}
	var raw []struct {
		Identifier string  `json:"identifier"`
		Timestamp  float64 `json:"timestamp"`
		Author     string  `json:"author"`
		Message    string  `json:"message"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode log: %w; body: %s", err, truncate(string(data), 300))
	}
	commits := make([]Commit, 0, len(raw))
	for _, r := range raw {
		commits = append(commits, Commit{
			ID:        r.Identifier,
			Timestamp: r.Timestamp,
			Author:    r.Author,
			Message:   r.Message,
		})
	}
	return commits, nil
}

// HeadCommit returns the latest commit id ("" when the database has no
// commit history yet or the log is unreadable — callers decide whether
// empty is fatal). One cheap call per invocation: ?count=1 makes the
// cost constant regardless of history depth (measured on the live rc3
// against a 179-commit database: ~0.06–0.25s vs ~1.0–2.0s for the full
// log — no cache needed for /meta's ≥5s poll cadence).
func (c *Client) HeadCommit() (string, error) {
	commits, err := c.Log(1)
	if err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "", nil
	}
	return commits[0].ID, nil
}

// RefExists reports whether ref names a commit of this database. Unknown
// commit ids are indistinguishable from genuine server faults at the
// TerminusDB layer (both answer HTTP 500 api:InternalServerError —
// probed live), so ref validation is an explicit full-log membership
// check rather than a "read at ref and see if it errors" probe. Cost is
// one /api/log call (full history) per pinned read — acceptable for an
// explicit history-navigation request.
func (c *Client) RefExists(ref string) (bool, error) {
	commits, err := c.Log(0)
	if err != nil {
		return false, err
	}
	for _, cm := range commits {
		if cm.ID == ref {
			return true, nil
		}
	}
	return false, nil
}
