package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Synthesized identifiers are name-based so that a retried attempt, a second
// credential and a replay all observe the same values without persisting them.
var codexNamespace = [16]byte{0x14, 0x90, 0x6b, 0x9b, 0x9f, 0xdf, 0x53, 0x1a, 0xc2, 0x64, 0x08, 0x28, 0x25, 0xca, 0xe9, 0x50}

var codexRawFalse, codexRawTrue = json.RawMessage("false"), json.RawMessage("true")

// fillMember keeps official member order when a container has to be created.
type fillMember struct {
	Name string
	Raw  json.RawMessage
}

// codexFill describes the stable Codex identity members synthesized for a
// caller that is not already recognised as Codex but is routed to Codex.
type codexFill struct {
	// Plan decides which member groups this fill emits. Official callers never
	// receive a fill, so they never reach the filters below.
	Plan          identityPlan
	Installation  string
	Session       string
	Flavor        string
	Model         string
	Effort        string
	TurnID        string
	ContextWindow string
	StartedAt     time.Time
	Workspace     string
	Window        int
	Lite          bool
}

func (f *codexFill) windowID() string { return f.Session + ":" + strconv.Itoa(f.Window) }

// turnMembers returns the members of X-Codex-Turn-Metadata in the order the
// observed official clients emit them. Optional values are omitted rather than
// sent empty. The plan filters group by group, but the surviving members keep
// the official order for every plan.
func (f *codexFill) turnMembers() []fillMember {
	identity := f.Plan.Identity == sourceDerive
	runtime := f.Plan.Runtime == sourceDerive
	timing := f.Plan.Timing == sourceDerive
	model := f.Plan.Model == sourceDerive

	members := make([]fillMember, 0, 24)
	if identity {
		members = append(members,
			fillMember{"installation_id", jsonString(f.Installation)},
			fillMember{"session_id", jsonString(f.Session)},
			fillMember{"thread_id", jsonString(f.Session)},
		)
	}
	if runtime {
		members = append(members, fillMember{"agent_name", jsonString("/root")})
	}
	if identity {
		members = append(members,
			fillMember{"turn_id", jsonString(f.TurnID)},
			fillMember{"window_id", jsonString(f.windowID())},
			fillMember{"window_number", json.RawMessage(strconv.Itoa(f.Window))},
			fillMember{"context_window_id", jsonString(f.ContextWindow)},
		)
	}
	if runtime {
		members = append(members,
			fillMember{"request_kind", jsonString("turn")},
			fillMember{"history_initialization", jsonString("new")},
		)
	}
	if identity {
		members = append(members, fillMember{"root_turn_id", jsonString(f.TurnID)})
	}
	if runtime {
		if f.Flavor != "hapi" {
			members = append(members, fillMember{"thread_source", jsonString("user")})
		}
		trigger := map[string]string{"tui": "user", "hapi": "queue", "desktop": "composer"}[f.Flavor]
		members = append(members,
			fillMember{"turn_trigger", jsonString(trigger)},
			// A caller that is not Codex itself is not sandboxed by Codex, so the
			// truthful pair is "none" plus full access.
			fillMember{"sandbox", jsonString("none")},
			fillMember{"sandbox_mode", jsonString("danger-full-access")},
			fillMember{"auto_review_enabled", codexRawFalse},
			fillMember{"node_repl_auto_review_required", codexRawTrue},
			fillMember{"node_repl_disabled", codexRawFalse},
		)
		if f.Workspace != "" {
			workspaces, _ := json.Marshal(map[string]any{f.Workspace: map[string]any{"has_changes": false}})
			members = append(members, fillMember{"workspaces", workspaces})
		}
	}
	if timing {
		members = append(members, fillMember{"turn_started_at_unix_ms", json.RawMessage(strconv.FormatInt(f.StartedAt.UnixMilli(), 10))})
	}
	if runtime {
		if f.Flavor == "desktop" {
			members = append(members, fillMember{"analytics_enabled", codexRawTrue})
		} else {
			members = append(members, fillMember{"analytics_enabled", codexRawFalse})
		}
	}
	if model {
		if f.Model != "" {
			members = append(members, fillMember{"model", jsonString(f.Model)})
		}
		if f.Effort != "" {
			members = append(members, fillMember{"reasoning_effort", jsonString(f.Effort)})
		}
	}
	if runtime {
		switch f.Flavor {
		case "desktop":
			members = append(members,
				fillMember{"client_type", jsonString("desktop_app")},
				fillMember{"in_space", codexRawFalse},
				fillMember{"source", jsonString("codex")},
				fillMember{"workspace_kind", jsonString("project")},
			)
		case "tui":
			members = append(members, fillMember{"workspace_kind", jsonString("projectless")})
		}
	}
	return members
}

// clientMembers mirrors the turn identity into client_metadata. The embedded
// turn string must equal the header value byte for byte. The body container is
// all-or-nothing: a plan either creates it with every derived member or keeps
// the caller's body untouched.
func (f *codexFill) clientMembers(turn string) []fillMember {
	if !f.Plan.BodyClientMetadata {
		return nil
	}
	return []fillMember{
		{"root_turn_id", jsonString(f.TurnID)},
		{"session_id", jsonString(f.Session)},
		{"thread_id", jsonString(f.Session)},
		{"turn_id", jsonString(f.TurnID)},
		{"x-codex-installation-id", jsonString(f.Installation)},
		{"x-codex-turn-metadata", jsonString(turn)},
		{"x-codex-window-id", jsonString(f.windowID())},
	}
}

// headers returns the companion headers official clients send next to the turn
// metadata. Responses-Lite flags are only emitted when the payload already uses
// that protocol, because CPA switches behaviour on them.
func (f *codexFill) headers() map[string]string {
	if !f.Plan.CompanionHeaders {
		return nil
	}
	out := map[string]string{
		"Thread-Id":         f.Session,
		"X-Codex-Window-Id": f.windowID(),
	}
	if f.Lite {
		out["X-Openai-Internal-Codex-Responses-Lite"] = "true"
		out["X-Codex-Exclude"] = "tools,usage.attribution"
		out["X-Codex-Exclude-Stream-Fields"] = "delta.sequence_number,reasoning.added.encrypted_content"
	}
	return out
}

func marshalMembers(members []fillMember) json.RawMessage {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, member := range members {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(jsonString(member.Name))
		out.WriteByte(':')
		out.Write(member.Raw)
	}
	out.WriteByte('}')
	return out.Bytes()
}

func uuidV5(name string) string {
	h := sha1.New()
	h.Write(codexNamespace[:])
	h.Write([]byte(name))
	sum := h.Sum(nil)
	var id [16]byte
	copy(id[:], sum[:16])
	id[6] = id[6]&0x0f | 0x50
	id[8] = id[8]&0x3f | 0x80
	return formatUUID(id)
}

// uuidV7At builds a time-ordered UUID whose random bits come from seed, so the
// value looks native while staying deterministic for the same logical turn.
func uuidV7At(at time.Time, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var id [16]byte
	binary.BigEndian.PutUint64(id[0:8], uint64(at.UnixMilli())<<16)
	copy(id[6:], sum[:10])
	id[6] = id[6]&0x0f | 0x70
	id[8] = id[8]&0x3f | 0x80
	return formatUUID(id)
}

func formatUUID(id [16]byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, b := range id {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, hexDigits[b>>4], hexDigits[b&0x0f])
	}
	return string(out)
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
	}
	return true
}

// normalizeSession turns a client session token into a bare UUID. The harness
// that sends "session-<uuid>" otherwise exposes a non-native session id.
func normalizeSession(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	for _, prefix := range []string{"session-", "session_", "sess-", "sess_"} {
		if strings.HasPrefix(lower, prefix) {
			raw = strings.TrimSpace(raw[len(prefix):])
			break
		}
	}
	if isUUID(raw) {
		return strings.ToLower(raw)
	}
	if raw == "" {
		return ""
	}
	return uuidV5("session\x00" + raw)
}

func promptCacheKey(root *jsonObject) string {
	if root == nil {
		return ""
	}
	raw, ok := root.values["prompt_cache_key"]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// codexModel prefers the model CPA selected for this attempt; before selection
// it falls back to the model carried by the payload itself.
func codexModel(selected string, root *jsonObject) string {
	if model := strings.TrimSpace(selected); model != "" {
		return model
	}
	if root == nil {
		return ""
	}
	raw, ok := root.values["model"]
	if !ok {
		return ""
	}
	var model string
	if json.Unmarshal(raw, &model) != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

func codexEffort(root *jsonObject) string {
	if root == nil {
		return ""
	}
	if raw, ok := root.values["reasoning"]; ok {
		if object, err := parseObject(raw); err == nil {
			if value, ok := object.values["effort"]; ok {
				var s string
				if json.Unmarshal(value, &s) == nil {
					if s = strings.TrimSpace(s); s != "" {
						return s
					}
				}
			}
		}
	}
	if raw, ok := root.values["reasoning_effort"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// responsesLiteBody mirrors CPA's own gate: the Responses-Lite protocol carries
// tools inside the input array and omits top-level tools.
func responsesLiteBody(root *jsonObject) bool {
	if root == nil {
		return false
	}
	if tools, ok := root.values["tools"]; ok && len(bytes.TrimSpace(tools)) > 2 {
		return false
	}
	raw, ok := root.values["input"]
	if !ok {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, item := range items {
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &probe) == nil && probe.Type == "additional_tools" {
			return true
		}
	}
	return false
}

func codexFlavor(ua string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	switch {
	case strings.HasPrefix(lower, "codex desktop"), strings.HasPrefix(lower, "codex_desktop"), strings.HasPrefix(lower, "codex-desktop"):
		return "desktop"
	case strings.HasPrefix(lower, "hapi"):
		return "hapi"
	default:
		return "tui"
	}
}

// buildCodexFill derives every synthesized value from data the request already
// carries plus the applied snapshot. It never reads prompt content.
func buildCodexFill(plan identityPlan, record record, req pluginapi.RequestInterceptRequest, m metadataInput, context requestContext, started time.Time, user string) *codexFill {
	if !plan.fills() {
		return nil
	}
	installation := strings.TrimSpace(record.TurnMetadata["installation_id"])
	if installation == "" {
		return nil
	}
	session := plan.Session.derive(req, m, context)
	if session == "" {
		return nil
	}
	ua := rewriteUserAgent(record, req.Headers)
	fill := &codexFill{
		Plan:         plan,
		Installation: installation,
		Session:      session,
		Flavor:       codexFlavor(ua),
		Model:        codexModel(req.Model, m.bodyRoot),
		Effort:       codexEffort(m.bodyRoot),
		StartedAt:    started,
		Window:       0,
		Lite:         responsesLiteBody(m.bodyRoot),
	}
	if fill.StartedAt.IsZero() {
		fill.StartedAt = time.Now()
	}
	fill.TurnID = uuidV7At(fill.StartedAt, "turn\x00"+context.RequestID+"\x00"+session+"\x00"+installation)
	fill.ContextWindow = uuidV5("window\x00" + session + "\x00" + strconv.Itoa(fill.Window))
	// Official clients expose one real workspace path. Only the tui flavor sends
	// it, and the caller exposes no path, so map the snapshot platform's usual
	// target directory instead of inventing an arbitrary tree.
	if fill.Flavor == "tui" {
		if rule, ok := rewriteRules[platformOf(ua)]; ok && user != "" {
			fill.Workspace = rule.Prefix + user + rule.Separator + "Documents" + rule.Separator + "workspace"
		}
	}
	return fill
}
