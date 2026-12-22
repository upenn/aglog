package internal

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const aglogVersion = "0.1.0"

// Desktop API v1 — the contract is spec/desktop-app.md §3 (normative).

// errorEnvelope builds the spec §3.1 error object; writeErr and the
// conformance fixtures (spec §3.3) share this one construction.
func errorEnvelope(code, msg string) map[string]any {
	return map[string]any{"error": map[string]string{"code": code, "message": msg}}
}

// proj is the /projects wire DTO (spec §3.2); the handler and the
// conformance fixtures (spec §3.3) share this one construction. Names is
// the materialized identity history (migration 005): one entry per PAST
// name with its validity interval, entry order = the order the project's
// names set references them (chronological by construction: rename/merge
// append). The CURRENT name is the live `name` label; the set carries
// closed intervals only.
type proj struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Names []projNameEntry `json:"names"`
}

// projNameEntry materializes one NameEntry in the /projects payload.
type projNameEntry struct {
	Name      string `json:"name"`
	ValidFrom string `json:"valid_from,omitempty"`
	ValidTo   string `json:"valid_to,omitempty"`
}

// buildProjectsList maps every project to the wire DTO, sorted by name
// ascending (the API's only ordering guarantee). entries is the store's
// NameEntry listing (c.NameEntriesAt(ref)); a names reference without a
// materialized document is skipped (a store cannot hold half a document).
func buildProjectsList(projects []Project, entries []NameEntry) []proj {
	byID := make(map[string]NameEntry, len(entries))
	for _, e := range entries {
		byID[e.ID()] = e
	}
	out := []proj{}
	for _, p := range projects {
		names := make([]projNameEntry, 0, len(p.Names()))
		for _, id := range p.Names() {
			if e, ok := byID[id]; ok {
				names = append(names, projNameEntry{
					Name:      e.Name(),
					ValidFrom: e.ValidFrom(),
					ValidTo:   e.ValidTo(),
				})
			}
		}
		out = append(out, proj{ID: p.ID(), Name: p.Name(), Names: names})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// BuildMux wires all /api/v1 endpoints; used by CmdServe and the tests.
func BuildMux(c *Client, token string) *http.ServeMux {
	mux := http.NewServeMux()

	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
	}
	writeErr := func(w http.ResponseWriter, status int, code, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(errorEnvelope(code, msg))
	}
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" {
				// Constant-time token compare (crypto/subtle) — the secret
				// must not leak through early-exit string comparison. The
				// scheme prefix is not secret material; a plain HasPrefix
				// check keeps "Bearer <token>" the only accepted form.
				const prefix = "Bearer "
				h := r.Header.Get("Authorization")
				if !strings.HasPrefix(h, prefix) ||
					subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, prefix)), []byte(token)) != 1 {
					writeErr(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
					return
				}
			}
			next(w, r)
		}
	}
	get := func(r *http.Request, k string) string { return r.URL.Query().Get(k) }
	// resolveRef reads ?ref (the M2.12 revision pin): "" = head, else a
	// commit id. A non-empty ref must name a commit of this database —
	// unknown ids answer 404 not_found (spec §3.2), decided by an
	// explicit full-log membership check because TerminusDB itself
	// answers 500 api:InternalServerError for unknown refs (probed
	// live), indistinguishable from a genuine fault. ok=false means the
	// response is already written.
	resolveRef := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		ref := get(r, "ref")
		if ref == "" {
			return "", true
		}
		exists, err := c.RefExists(ref)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return "", false
		}
		if !exists {
			writeErr(w, http.StatusNotFound, "not_found", "ref "+ref+" not found")
			return "", false
		}
		return ref, true
	}
	// days parses the days query parameter strictly (spec §3.2: non-integer
	// AND negative values are treated as 0). strconv.Atoi, not fmt.Sscanf —
	// Sscanf silently partial-parses "7abc" to 7; Atoi rejects it.
	days := func(r *http.Request) int {
		n, err := strconv.Atoi(get(r, "days"))
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	// daysOrDefault honors an explicit days value (including 0) and falls
	// back to def when the parameter is omitted — /review's spec §3.2
	// default of 7.
	daysOrDefault := func(r *http.Request, def int) int {
		if get(r, "days") == "" {
			return def
		}
		return days(r)
	}

	mux.HandleFunc("GET /api/v1/meta", auth(func(w http.ResponseWriter, r *http.Request) {
		// revision (M2.12): the head commit id — the change signal the
		// client's FR-17 poll compares. One ?count=1 /api/log call per
		// request: measured ~0.06–0.25s on the live rc3 (constant —
		// bounded by count, not history depth), cheap enough for the
		// ≥5s poll cadence that no cache is warranted. Unreadable log
		// (or a DB with no commits yet) serializes as "" — up:false in
		// the same payload already carries the outage.
		revision, err := c.HeadCommit()
		if err != nil {
			revision = ""
		}
		writeJSON(w, map[string]any{
			"product":  "aglog",
			"version":  aglogVersion,
			"api":      1,
			"database": c.cfg.Account + "/" + c.cfg.DB,
			"up":       c.Ping(),
			"revision": revision,
		})
	}))

	mux.HandleFunc("GET /api/v1/revisions", auth(func(w http.ResponseWriter, r *http.Request) {
		// Revision history (M2.12, spec §3.2): recent commits newest-first.
		// The limit coerces (bad/missing → 50, clamps at 500) and is passed
		// to the server-side ?count so the log fetch is bounded.
		revs, err := FetchRevisions(c, revisionsLimit(r))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, revs)
	}))

	mux.HandleFunc("GET /api/v1/graph", auth(func(w http.ResponseWriter, r *http.Request) {
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		g, err := FetchGraph(c, GraphOptions{Days: days(r), ProjectID: get(r, "project"), Ref: ref})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, g)
	}))

	mux.HandleFunc("GET /api/v1/doc", auth(func(w http.ResponseWriter, r *http.Request) {
		id := get(r, "id")
		if id == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "id parameter required")
			return
		}
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		doc, found, err := c.GetOneAt(id, ref)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		if !found {
			writeErr(w, http.StatusNotFound, "not_found", id+" not found")
			return
		}
		writeJSON(w, doc)
	}))

	mux.HandleFunc("GET /api/v1/projects", auth(func(w http.ResponseWriter, r *http.Request) {
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		projects, err := c.ProjectsAt(ref)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		// The names history materializes with the listing (one read per
		// request — the entries listing is per-database, not per-project).
		entries, err := c.NameEntriesAt(ref)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, buildProjectsList(projects, entries))
	}))

	mux.HandleFunc("GET /api/v1/knowledge", auth(func(w http.ResponseWriter, r *http.Request) {
		// All-Projects knowledge read (spec §3.2). Every filter is optional and
		// pushed into the WOQL query by CollectKnowledge; no parameters means
		// every knowledge document. The derived project/actors context rides
		// along so the client can filter/jump without extra fetches.
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		items, err := CollectKnowledge(c, KnowledgeOptions{
			ProjectID: get(r, "project"),
			ConceptID: get(r, "concept"),
			ActorID:   get(r, "actor"),
			Days:      days(r),
			Query:     get(r, "q"),
			Ref:       ref,
		})
		if err != nil {
			if errors.Is(err, errUnsafeKnowledgeQuery) {
				writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, items)
	}))

	mux.HandleFunc("GET /api/v1/timeline", auth(func(w http.ResponseWriter, r *http.Request) {
		projectID := get(r, "project")
		if projectID == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "project parameter required")
			return
		}
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		d, err := CollectWorkstream(c, projectID, days(r), ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeErr(w, http.StatusNotFound, "not_found", err.Error())
			} else {
				writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			}
			return
		}
		writeJSON(w, d)
	}))

	mux.HandleFunc("GET /api/v1/workstream", auth(func(w http.ResponseWriter, r *http.Request) {
		projectID := get(r, "project")
		if projectID == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "project parameter required")
			return
		}
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		d, err := CollectWorkstream(c, projectID, days(r), ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeErr(w, http.StatusNotFound, "not_found", err.Error())
			} else {
				writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			}
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte(RenderWorkstream(d.Project, d.Sessions, d.Activities, d.Knowledge)))
	}))

	mux.HandleFunc("GET /api/v1/review", auth(func(w http.ResponseWriter, r *http.Request) {
		// Production path: the reference WOQL queries decide, the renderer
		// presents (plan Task 18c) — the same decision rules the pinned
		// AglogQuery document exposes to any implementation. ?ref pins
		// both the queries and the document reads to that commit (M2.12).
		ref, ok := resolveRef(w, r)
		if !ok {
			return
		}
		rf, err := BuildReviewFindings(c, time.Now().UTC(), daysOrDefault(r, 7), ref)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, rf)
	}))

	mux.HandleFunc("GET /api/v1/cluster", auth(func(w http.ResponseWriter, r *http.Request) {
		// Read-only semantic clustering (spec §3.2): k coerces to the
		// default on bad values and clamps at the ceiling; the effective
		// value is echoed in the response.
		// LIVE-ONLY (M2.12): the vector index has no historical state, so
		// ?ref is rejected loudly — 400 bad_request, never a silent head
		// read that would masquerade as the requested revision.
		if ref := get(r, "ref"); ref != "" {
			writeErr(w, http.StatusBadRequest, "bad_request",
				"cluster is live-only: the vector index has no historical state (ref "+ref+" not supported)")
			return
		}
		resp, err := FetchClusters(c, clusterK(r), time.Now().UTC())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSON(w, resp)
	}))

	mux.HandleFunc("POST /api/v1/link", auth(func(w http.ResponseWriter, r *http.Request) {
		// 1 MiB body cap (spec §3.1 Body cap): oversized requests fail as
		// 400 bad_request instead of being buffered in full.
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req struct {
			Subject   string `json:"subject"`
			Predicate string `json:"predicate"`
			Object    string `json:"object"`
			Author    string `json:"author"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if req.Subject == "" || req.Predicate == "" || req.Object == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "subject, predicate and object are required")
			return
		}
		result, err := ApplyLink(c, req.Subject, req.Predicate, req.Object, req.Author)
		if err != nil {
			// Sentinel matching (spec §3.1) — never message text: a DB error
			// whose text happens to contain "not found" is a server error.
			switch {
			case errors.Is(err, ErrPredicateNotAllowed):
				writeErr(w, http.StatusBadRequest, "predicate_not_allowed", err.Error())
			case errors.Is(err, ErrInvalidSubject):
				// Spec §3.2: a ModelUsage subject is rejected with 400
				// invalid_subject — never rewired, and never a server
				// error (the sentinel is not a fault).
				writeErr(w, http.StatusBadRequest, "invalid_subject", err.Error())
			case errors.Is(err, ErrNotFound):
				writeErr(w, http.StatusNotFound, "not_found", err.Error())
			default:
				writeErr(w, http.StatusInternalServerError, "server_error", err.Error())
			}
			return
		}
		writeJSON(w, map[string]string{"result": result})
	}))

	return mux
}

// unixListener removes its socket file on Close so a clean stop never
// leaves a stale socket behind. A killed process still leaves one; the
// startup path in listenUnix handles that case.
type unixListener struct {
	net.Listener
	path string
}

func (l *unixListener) Close() error {
	err := l.Listener.Close()
	_ = os.Remove(l.path)
	return err
}

// listenUnix creates a per-user unix-domain listener at path: the socket
// is 0600, and parent directories it creates are 0700 (a pre-existing
// directory keeps its mode). A stale socket from a dead server is
// replaced; a live one is refused rather than unlinked out from under its
// owner; a non-socket file at path is never removed.
func listenUnix(path string) (net.Listener, error) {
	// sun_path is 104 bytes on macOS/BSD (108 on Linux); reject longer
	// paths with a clear message instead of a bare "bind: invalid
	// argument". 104 is the portable ceiling.
	if len(path) >= 104 {
		return nil, fmt.Errorf("unix socket path too long (%d bytes; max 103): %s", len(path), path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket file %s", path)
		}
		conn, derr := net.DialTimeout("unix", path, 500*time.Millisecond)
		if derr == nil {
			conn.Close()
			return nil, fmt.Errorf("unix socket %s is already in use", path)
		}
		// Only a refused connection proves the socket is stale. A
		// timeout or permission error means we cannot tell, and
		// unlinking a live socket would strand its owner.
		if !errors.Is(derr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("cannot determine whether unix socket %s is live: %w", path, derr)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// The socket file's mode is umask-dependent; pin it. The 0700 parent
	// directory is the real boundary, but 0600 keeps the socket itself
	// from being world-writable under a permissive umask.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return &unixListener{Listener: ln, path: path}, nil
}

// serveListener picks the configured transport: a unix-domain socket when
// --unix-socket is set, else loopback TCP. --port must not be set
// explicitly alongside --unix-socket (silently ignoring it would hide a
// misconfigured supervisor). The returned endpoint is operator-facing.
func serveListener(port int, portSet bool, unixSocket string) (net.Listener, string, error) {
	if unixSocket != "" {
		if portSet {
			return nil, "", errors.New("--port and --unix-socket are mutually exclusive")
		}
		ln, err := listenUnix(unixSocket)
		if err != nil {
			return nil, "", err
		}
		return ln, "unix://" + unixSocket, nil
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", err
	}
	return ln, "http://" + addr, nil
}

// resolveServeToken picks the bearer-token source: --token-file, then an
// explicitly-set --token, then AGLOG_TOKEN. An explicit flag overrides
// the environment; --token and --token-file are mutually exclusive. The
// file holds the raw token only; stray trailing line terminators are
// trimmed (strings.TrimRight takes a cutset, not a suffix: any mix of
// trailing '\r' and '\n' characters is removed, not just one line
// terminator).
func resolveServeToken(token string, tokenSet bool, tokenFile string) (string, error) {
	if tokenFile != "" {
		if tokenSet {
			return "", errors.New("--token and --token-file are mutually exclusive")
		}
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		tok := strings.TrimRight(string(b), "\r\n")
		if tok == "" {
			return "", fmt.Errorf("token file %s is empty", tokenFile)
		}
		return tok, nil
	}
	if tokenSet {
		return token, nil
	}
	return os.Getenv("AGLOG_TOKEN"), nil
}

// CmdServe runs the Desktop API server on loopback TCP or a unix socket.
func CmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", 8787, "listen port")
	token := fs.String("token", "", "require Authorization: Bearer TOKEN (or AGLOG_TOKEN)")
	tokenFile := fs.String("token-file", "", "read the bearer token from PATH (raw; trailing line terminators trimmed)")
	unixSocket := fs.String("unix-socket", "", "listen on unix domain socket PATH instead of loopback TCP")
	if err := fs.Parse(args); err != nil {
		return err
	}
	portSet, tokenSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			portSet = true
		case "token":
			tokenSet = true
		}
	})
	tok, err := resolveServeToken(*token, tokenSet, *tokenFile)
	if err != nil {
		return err
	}
	c := NewClient(LoadConfig())
	ln, endpoint, err := serveListener(*port, portSet, *unixSocket)
	if err != nil {
		return err
	}
	fmt.Printf("aglog serve: %s\n", endpoint)
	// Explicit timeouts: a desktop-local CLI server, but still not willing
	// to let a stuck peer hold a connection open forever. No
	// graceful-shutdown signal handling — serve is a foreground tool; Ctrl-C
	// is the shutdown. (unixListener removes its socket on a clean Close;
	// a killed process's stale socket is replaced at the next start.)
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// WriteTimeout bounds the WHOLE handler + response write. Raised
		// 30s → 120s (2026-12-02): a legitimate read handler can compute
		// for tens of seconds on a large graph, and at 30s the write was
		// silently killed mid-flight — live-observed as a connection reset
		// with zero response bytes (curl exit 52, HTTP 000) after a ~54s
		// /cluster run, while the daemon stayed healthy. Reads stay tight
		// (request bodies are tiny); the generous budget belongs to
		// compute-heavy GETs. See docs/operations.md §7.
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  60 * time.Second,
		Handler:      BuildMux(c, tok),
	}
	return srv.Serve(ln)
}
