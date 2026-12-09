package internal

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// UsageAddInput is the transport-neutral usage-write envelope. The CLI
// fills it from flags (telemetry parsed from a file/stdin); the MCP
// aglog_usage tool fills the same fields with inline raw JSON. At is an
// optional raw RFC3339 timestamp; Telemetry is present exactly when
// HasTelemetry is true (including an explicit JSON null).
type UsageAddInput struct {
	Provider         string
	Model            string
	Session          string
	Activity         string
	ReasoningLevel   string
	At               string
	ProviderEndpoint string
	ProviderKind     string
	Telemetry        any
	HasTelemetry     bool
}

// UsageAddResult carries the new runtime usage id and the resolved
// identities for the caller.
type UsageAddResult struct {
	UsageID    string `json:"usage"`
	ModelID    string `json:"model"`
	ProviderID string `json:"provider"`
	SessionID  string `json:"session"`
	ActivityID string `json:"activity"`
}

// CmdUsage dispatches `aglog usage add`.
func CmdUsage(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog usage add --provider P --model M [--session id] [--activity id] [--reasoning-level R] [--at RFC3339] [--provider-endpoint E] [--provider-kind K] [--telemetry path|-]")
	}
	switch args[0] {
	case "add":
		return usageAdd(args[1:])
	default:
		return fmt.Errorf("unknown usage subcommand %q (allowed: add)", args[0])
	}
}

func usageAdd(args []string) error {
	fs := flag.NewFlagSet("usage add", flag.ExitOnError)
	provider := fs.String("provider", "", "provider name (required)")
	model := fs.String("model", "", "model name (required)")
	session := fs.String("session", "", "session id (default: activity's session, else active .aglog-session.json)")
	activity := fs.String("activity", "", "activity id (must belong to the resolved session)")
	reasoning := fs.String("reasoning-level", "", "provider-specific reasoning level (free string; trimmed)")
	at := fs.String("at", "", "explicit RFC3339 timestamp (default: now UTC)")
	providerEndpoint := fs.String("provider-endpoint", "", "provider endpoint URL (absolute http/https; no userinfo/query/fragment)")
	providerKind := fs.String("provider-kind", "", "provider kind metadata")
	telemetry := fs.String("telemetry", "", "JSON telemetry file, or - for stdin (stored as sys:JSON)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !nonBlank(*provider) || !nonBlank(*model) {
		return errors.New("usage add requires --provider and --model")
	}
	in := UsageAddInput{
		Provider: *provider, Model: *model, Session: *session, Activity: *activity,
		ReasoningLevel: *reasoning, At: *at,
		ProviderEndpoint: *providerEndpoint, ProviderKind: *providerKind,
	}
	if *telemetry != "" {
		v, err := readTelemetryJSON(*telemetry)
		if err != nil {
			return err
		}
		in.Telemetry = v
		in.HasTelemetry = true
	}
	res, err := AddUsage(NewClient(LoadConfig()), in)
	if err != nil {
		return err
	}
	// The CLI contract is JSON containing the new usage id and the
	// resolved identities. Keep both "usage" and "usage_id" spellings so
	// shell consumers can use the explicit id key; MCP returns the bare
	// domain UsageAddResult (its "usage" key) so CLI/MCP results stay
	// comparable.
	out := map[string]any{
		"usage":    res.UsageID,
		"usage_id": res.UsageID,
		"model":    res.ModelID,
		"provider": res.ProviderID,
		"session":  res.SessionID,
		"activity": res.ActivityID,
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

// telemetryStorageValue maps a decoded JSON value to its document-API
// wire form. Only top-level null needs special handling: Optional
// sys:JSON drops a bare null, while the expanded JSON-LD value form
// {"@value": null} is stored as a present sys:JSON null.
func telemetryStorageValue(v any) any {
	if v == nil {
		return map[string]any{"@value": nil}
	}
	// MCP callers may hand through json.RawMessage instead of a decoded
	// value; a raw top-level null has the same Optional-sys:JSON problem.
	if raw, ok := v.(json.RawMessage); ok && strings.TrimSpace(string(raw)) == "null" {
		return map[string]any{"@value": nil}
	}
	return v
}

// readTelemetryJSON reads a telemetry payload from a file or stdin (`-`)
// and decodes exactly one JSON value with UseNumber, preserving numeric
// lexemes for sys:JSON. An explicit null decodes to nil and is still a
// present telemetry value (HasTelemetry is tracked by the caller).
func readTelemetryJSON(spec string) (any, error) {
	raw, err := readDetail(spec)
	if err != nil {
		return nil, err
	}
	var v any
	if err := readJSON([]byte(raw), &v); err != nil {
		return nil, fmt.Errorf("invalid --telemetry JSON: %w", err)
	}
	return v, nil
}

// AddUsage is the shared usage-write domain: Provider/Model upserts and
// exactly one new ModelUsage commit in ONE transaction. It never modifies
// the legacy Session.model/provider strings. Runtime usage ids are
// server-minted UuidV7s, so even identical calls are distinct uses.
func AddUsage(c *Client, in UsageAddInput) (UsageAddResult, error) {
	var res UsageAddResult
	if !nonBlank(in.Provider) || !nonBlank(in.Model) {
		return res, errors.New("usage add requires --provider and --model")
	}
	plan, err := planProviderModel(in.Provider, in.Model, in.ProviderEndpoint, in.ProviderKind)
	if err != nil {
		return res, err
	}
	if !plan.ProviderSet || !plan.ModelSet || plan.ModelID == "" {
		return res, errors.New("usage add requires --provider and --model")
	}
	at := nowUTC()
	if in.At != "" {
		parsed, err := parseAt(in.At)
		if err != nil {
			return res, err
		}
		at = parsed
	}
	reasoning := strings.TrimSpace(in.ReasoningLevel)
	sessionID, activityID, err := resolveUsageSession(c, in.Session, in.Activity)
	if err != nil {
		return res, err
	}

	b := newUpsertBatch(c)
	if _, err := upsertProvider(c, b, plan); err != nil {
		return res, err
	}
	if _, err := upsertModel(c, b, plan); err != nil {
		return res, err
	}
	usage := map[string]any{
		"@type":   "ModelUsage",
		"model":   plan.ModelID,
		"session": sessionID,
		"at":      at,
	}
	if reasoning != "" {
		usage["reasoning_level"] = reasoning
	}
	if activityID != "" {
		usage["activity"] = activityID
	}
	if in.HasTelemetry {
		// Present null stays present. TerminusDB's Optional sys:JSON
		// treats a bare JSON null as "no value" and drops the
		// property, so encode top-level null through JSON-LD's
		// expanded value form; the document API stores it as a
		// sys:JSON null and returns the key with a null value.
		usage["telemetry"] = telemetryStorageValue(in.Telemetry)
	}
	id, err := b.flush(usage, "aglog",
		fmt.Sprintf("usage add: %s %s", plan.ProviderID, plan.ModelID))
	if err != nil {
		return res, err
	}
	return UsageAddResult{
		UsageID: id, ModelID: plan.ModelID, ProviderID: plan.ProviderID,
		SessionID: sessionID, ActivityID: activityID,
	}, nil
}

// resolveUsageSession implements the usage session-resolution contract:
// explicit --session, else the activity's session, else the active
// .aglog-session.json. When both an explicit session and an activity are
// supplied, the activity MUST belong to that session.
func resolveUsageSession(c *Client, sessionArg, activityArg string) (sessionID, activityID string, err error) {
	sessionArg = strings.TrimSpace(sessionArg)
	activityArg = strings.TrimSpace(activityArg)
	if sessionArg != "" {
		sid := sessionArg
		if !strings.HasPrefix(sid, "Session/") {
			sid = "Session/" + sid
		}
		if err := requireSession(c, sid); err != nil {
			return "", "", err
		}
		if activityArg == "" {
			return sid, "", nil
		}
		aid := activityArg
		if !strings.HasPrefix(aid, "Activity/") {
			aid = "Activity/" + aid
		}
		adoc, found, err := c.GetOne(aid)
		if err != nil {
			return "", "", err
		}
		if !found || typeOf(adoc) != "Activity" {
			return "", "", sentinelErrorf(ErrNotFound, "activity %s not found", aid)
		}
		if got := str(adoc, "session"); got != sid {
			return "", "", fmt.Errorf("activity %s belongs to session %s, not resolved session %s", aid, got, sid)
		}
		return sid, aid, nil
	}
	if activityArg != "" {
		aid := activityArg
		if !strings.HasPrefix(aid, "Activity/") {
			aid = "Activity/" + aid
		}
		adoc, found, err := c.GetOne(aid)
		if err != nil {
			return "", "", err
		}
		if !found || typeOf(adoc) != "Activity" {
			return "", "", sentinelErrorf(ErrNotFound, "activity %s not found", aid)
		}
		sid := str(adoc, "session")
		if sid == "" {
			return "", "", fmt.Errorf("activity %s has no session", aid)
		}
		if err := requireSession(c, sid); err != nil {
			return "", "", err
		}
		return sid, aid, nil
	}
	st, found, err := ReadState()
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errors.New("no active session in this directory (aglog session start first)")
	}
	if st.Ended {
		return "", "", errEndedSession(st.SessionID)
	}
	if err := requireSession(c, st.SessionID); err != nil {
		return "", "", err
	}
	return st.SessionID, "", nil
}

// requireSession verifies that id resolves to a Session document.
func requireSession(c *Client, id string) error {
	doc, found, err := c.GetOne(id)
	if err != nil {
		return err
	}
	if !found || typeOf(doc) != "Session" {
		return errSessionNotFound(id)
	}
	return nil
}
