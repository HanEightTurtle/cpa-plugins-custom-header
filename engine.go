package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxStoreSize = 32 << 20
const maxRecords = 2048
const maxPendingRequests = 10000

type config struct {
	DataPath          string `yaml:"data_path" json:"data_path"`
	ManagementBaseURL string `yaml:"management_base_url" json:"management_base_url"`
}

func defaultConfig() config {
	return config{DataPath: "/CLIProxyAPI/data/custom-header.json", ManagementBaseURL: "http://127.0.0.1:8317"}
}
func (c *config) validate() error {
	if strings.TrimSpace(c.DataPath) == "" {
		return errors.New("data_path is required")
	}
	abs, err := filepath.Abs(c.DataPath)
	if err != nil {
		return errors.New("invalid data_path")
	}
	c.DataPath = abs
	u, err := url.Parse(c.ManagementBaseURL)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("management_base_url must be a local HTTP(S) origin")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("management_base_url must use localhost or a loopback IP")
	}
	c.ManagementBaseURL = strings.TrimRight(c.ManagementBaseURL, "/")
	return nil
}

type record struct {
	ID           string            `json:"id"`
	CallerID     string            `json:"caller_id"`
	KeyLabel     string            `json:"key_label"`
	Family       string            `json:"family"`
	Headers      map[string]string `json:"headers"`
	TurnMetadata map[string]string `json:"turn_metadata,omitempty"`
	Timezone     string            `json:"timezone,omitempty"`
	FirstSeen    time.Time         `json:"first_seen"`
	LastSeen     time.Time         `json:"last_seen"`
}
type snapshot struct {
	Record    record               `json:"record"`
	Source    *configurationSource `json:"source,omitempty"`
	AppliedAt time.Time            `json:"applied_at"`
	Native    *nativeState         `json:"native,omitempty"`
}
type document struct {
	Format     string                      `json:"format"`
	Version    int                         `json:"version"`
	Records    map[string]record           `json:"records"`
	Applied    map[string]snapshot         `json:"applied"`
	Latest     map[string]requestContext   `json:"latest"`
	Classes    map[string]classObservation `json:"classes,omitempty"`
	Gatekeeper gatekeeper                  `json:"gatekeeper"`
	Recovery   []nativeChange              `json:"recovery,omitempty"`
}
type pendingRequest struct {
	Applied        map[string]snapshot
	Started        time.Time
	Before         time.Time
	StoreEpoch     uint64
	SocketSession  string
	PinnedAuth     string
	Replayed       bool
	ClaudeFallback bool
	Class          clientClass
	ClassObs       *classObservation
	TitleHelper    bool
	Context        requestContext
}
type counters struct {
	Captured   uint64 `json:"captured_requests"`
	Injected   uint64 `json:"injected_attempts"`
	Unresolved uint64 `json:"unresolved_attempts"`
}
type engine struct {
	mu          sync.Mutex
	persistMu   sync.Mutex
	cfg         config
	doc         document
	pending     map[string]pendingRequest
	replay      map[string]pendingRequest
	storeEpoch  uint64
	derived     derivedCache
	lookup      func(string) (string, string, error)
	credential  func(string) (map[string]any, error)
	transition  bool
	write       func(string, []byte) error
	stats       counters
	lastError   string
	lookupError string
	loadBlocked bool
	generation  uint64
	saved       uint64
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
	started     bool
	closed      bool
}

func emptyDocument() document {
	return document{Format: storeFormat, Version: storeVersion, Records: make(map[string]record), Applied: make(map[string]snapshot), Latest: make(map[string]requestContext), Classes: make(map[string]classObservation)}
}
func newEngine(cfg config, lookup func(string) (string, string, error)) *engine {
	e := &engine{cfg: cfg, doc: emptyDocument(), pending: make(map[string]pendingRequest), replay: make(map[string]pendingRequest), lookup: lookup, write: atomicWrite, stop: make(chan struct{}), done: make(chan struct{})}
	doc, err := loadDocument(cfg.DataPath)
	if err != nil {
		e.lastError = "数据文件无法载入，现有数据已保留：" + err.Error()
		e.loadBlocked = true
	} else {
		e.doc = doc
		// An empty data path is initialized on the next flush.
		e.generation++
	}
	return e
}
func (e *engine) start() {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()
	go func() {
		defer close(e.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				e.runMaintenance()
			case <-e.stop:
				return
			}
		}
	}()
}
func (e *engine) close() {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		started := e.started
		e.mu.Unlock()
		if started {
			close(e.stop)
			<-e.done
		}
		e.flush()
		e.mu.Lock()
		clear(e.pending)
		clear(e.replay)
		e.derived = derivedCache{}
		e.mu.Unlock()
	})
}

// runMaintenance isolates background persistence and expiry from the host
// process: an unexpected panic must not terminate CPA or stop the ticker.
func (e *engine) runMaintenance() {
	defer func() {
		if recover() == nil {
			return
		}
		e.mu.Lock()
		e.lastError = "后台维护任务异常，已跳过本轮。"
		e.mu.Unlock()
	}()
	e.expire()
	e.flush()
}

func (e *engine) before(req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	empty := pluginapi.RequestInterceptResponse{}
	if req.RequestID == "" || req.Metadata["source"] == "plugin_host_model_callback" {
		return empty
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return empty
	}
	now := time.Now().UTC()
	socket, _ := req.Metadata["execution_session_id"].(string)
	if req.SourceFormat != "openai-response" || !req.Stream {
		socket = ""
	}
	pinned, _ := req.Metadata["pinned_auth_id"].(string)
	pending, exists := e.pending[req.RequestID]
	if !exists {
		if prior, ok := e.replay[req.RequestID]; ok && now.Sub(prior.Context.CompletedAt) <= replayRetention {
			pending, exists = prior, true
		}
	}
	blocked := e.transition || len(e.doc.Recovery) > 0 || e.loadBlocked
	if exists {
		if socket != "" && socket == pending.SocketSession && excludedCredential(req.Metadata, pending.PinnedAuth) && !pending.Replayed {
			delete(e.replay, req.RequestID)
			pending.Before, pending.Replayed = now, true
			c := &pending.Context
			c.Provider, c.AuthID, c.AuthIndex, c.Model, c.ToFormat, c.AppliedRecordID, c.Outcome = "", "", "", "", "", "", ""
			c.CompletedAt, c.Rewrite = time.Time{}, nil
			e.pending[req.RequestID] = pending
		}
		if blocked {
			return rejectRequest(opError(503, "指纹配置正在变更或等待恢复，请稍后重试。"))
		}
		return empty
	}
	if blocked {
		return rejectRequest(opError(503, "指纹配置正在变更或等待恢复，请稍后重试。"))
	}
	if len(e.pending) >= maxPendingRequests {
		return rejectRequest(opError(503, "在途请求过多，请稍后重试。"))
	}
	pending = pendingRequest{
		Applied: freezeSnapshots(e.doc.Applied), Started: now, Before: now, StoreEpoch: e.storeEpoch,
		SocketSession: socket, PinnedAuth: pinned, ClaudeFallback: claudeMessagesFallback(req),
		// Classify before identifyFamily can return early for an unknown caller:
		// after() must still know the caller class for those requests.
		Class: classify(req.Headers),
	}
	e.pending[req.RequestID] = pending
	caller, _ := req.Metadata["caller_scope"].(string)
	family, err := identifyFamily(req.Headers)
	if err != nil {
		return rejectRequest(err)
	}
	if family == "" {
		pending.TitleHelper = titleHelperPurpose(req.Headers) || titleHelperRequest(req.Body)
		// DSH has no identity family, so it never becomes a snapshot. Keep one
		// read-only observation per caller so the management page can show what
		// the harness actually sent.
		if pending.Class == classDSH && validID(caller) {
			observation := classObservation{
				Class:        pending.Class,
				CallerID:     caller,
				KeyLabel:     boundedText(keyLabel(caller, req.Headers), 512),
				UserAgent:    boundedText(singleHeader(req.Headers, "User-Agent"), 512),
				Originator:   boundedText(singleHeader(req.Headers, "Originator"), 512),
				SessionToken: boundedText(classSessionToken(req.Headers), 512),
				StartedAt:    now,
			}
			observation.SessionID = normalizeSession(observation.SessionToken)
			pending.ClassObs = &observation
		}
		e.pending[req.RequestID] = pending
		return empty
	}
	if err := e.doc.Gatekeeper.check(family, req.Headers); err != nil {
		return rejectRequest(err)
	}
	if !validID(caller) {
		return rejectRequest(opError(400, "缺少有效的调用方标识。"))
	}
	var fields map[string]string
	var derived *derivedInput
	var environment *environmentTime
	var zone string
	if family == "codex" {
		m, err := inspectMetadata(req.Headers, req.Body)
		if err != nil {
			return rejectRequest(err)
		}
		fields = m.projection
		input := projectDerived(m)
		derived = &input
		timing := inspectTimezone(m.bodyRoot, req.SourceFormat)
		zone = timing.capturedZone()
		environment = &timing.summary
	}
	headers, err := filterHeaders(family, req.Headers)
	if err != nil {
		var op *operationError
		if errors.As(err, &op) {
			return rejectRequest(err)
		}
		return rejectRequest(opError(400, "检测到不合法或重复的特征字段。"))
	}
	id := featureRecordID(caller, family, headers, fields, zone)
	pending.Context = requestContext{CallerID: caller, Family: family, RecordID: id, Headers: cloneHeaders(headers), RequestID: boundedText(req.RequestID, 256), TraceID: boundedText(req.TraceID, 256), StartedAt: now, SourceFormat: boundedText(req.SourceFormat, 64), Stream: req.Stream, ClaudeNativePossible: claudeNativeCandidate(req.Headers), ClaudeProtected: family == "claude" && !pending.ClaudeFallback}
	pending.Context.TurnMetadata = cloneHeaders(fields)
	pending.Context.Timezone, pending.Context.TimezoneCaptured = zone, family == "codex"
	e.pending[req.RequestID] = pending
	if derived != nil {
		e.derived.put(pending.Context, derivedObservation{Input: *derived, TimeInput: environment})
	}
	old, exists := e.doc.Records[id]
	if !exists {
		trimRecordGroup(e.doc.Records, caller, family, snapshotsPerKey-1)
	}
	if !exists && len(e.doc.Records) >= maxRecords {
		e.lastError = "采集记录已达上限，请删除不再使用的记录。"
		return empty
	}
	firstSeen := old.FirstSeen
	if !exists {
		firstSeen = now
	}
	e.doc.Records[id] = record{ID: id, CallerID: caller, KeyLabel: keyLabel(caller, req.Headers), Family: family, Headers: headers, TurnMetadata: fields, Timezone: zone, FirstSeen: firstSeen, LastSeen: now}
	e.generation++
	e.stats.Captured++
	return empty
}

// passThrough leaves the request untouched while stripping the hop-local
// title-helper purpose tag, so the marker never reaches the upstream provider.
func passThrough(h http.Header) pluginapi.RequestInterceptResponse {
	if singleHeader(h, titleHelperPurposeHeader) == "" {
		return pluginapi.RequestInterceptResponse{}
	}
	return pluginapi.RequestInterceptResponse{ClearHeaders: []string{titleHelperPurposeHeader}}
}

func (e *engine) after(req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	e.mu.Lock()
	pending, exists := e.pending[req.RequestID]
	if pending.Replayed {
		if pinned, _ := req.Metadata["pinned_auth_id"].(string); pinned != "" && pinned == pending.PinnedAuth {
			e.mu.Unlock()
			return pluginapi.RequestInterceptResponse{}
		}
	}
	blocked := e.transition || len(e.doc.Recovery) > 0 || e.loadBlocked
	if exists {
		pending.Context.Attempts++
		pending.Context.Rewrite = nil
		e.pending[req.RequestID] = pending
		if observation, ok := e.derived.get(pending.Context); ok {
			observation.AttemptInput, observation.Output = nil, nil
			observation.TimeOutput = nil
			observation.UserAgent = ""
			observation.User = ""
			observation.Attempt = pending.Context.Attempts
			e.derived.put(pending.Context, observation)
		}
	}
	e.mu.Unlock()
	if !exists {
		return pluginapi.RequestInterceptResponse{}
	}
	if blocked {
		return rejectRequest(opError(503, "指纹配置正在变更或等待恢复，请稍后重试。"))
	}
	index, _ := req.Metadata["selected_auth_index"].(string)
	selectedID, _ := req.Metadata["selected_auth_id"].(string)
	provider, configKey, apiKey, err := e.selectedProvider(selectedID, index)
	e.mu.Lock()
	blocked = e.transition || len(e.doc.Recovery) > 0 || e.loadBlocked
	active := e.doc.Applied[provider]
	changedNative := (active.Native != nil || pending.Applied[provider].Native != nil) && active.AppliedAt != pending.Applied[provider].AppliedAt
	if current, ok := e.pending[req.RequestID]; ok && current.Context.Attempts == pending.Context.Attempts && current.Started == pending.Started {
		current.Context.Provider = boundedText(provider, 512)
		current.Context.AuthID = boundedText(selectedID, 512)
		current.Context.AuthIndex = boundedText(index, 256)
		current.Context.Model = boundedText(req.Model, 256)
		current.Context.ToFormat = boundedText(req.ToFormat, 64)
		current.Context.Stream = req.Stream
		current.Context.AppliedRecordID = pending.Applied[provider].Record.ID
		if current.ClassObs != nil {
			current.ClassObs.Provider = boundedText(provider, 512)
			current.ClassObs.Model = boundedText(req.Model, 256)
			current.ClassObs.ToFormat = boundedText(req.ToFormat, 64)
			current.ClassObs.Attempts = current.Context.Attempts
			current.ClassObs.AppliedRecordID = current.Context.AppliedRecordID
		}
		e.pending[req.RequestID] = current
	}
	e.mu.Unlock()
	if blocked {
		return rejectRequest(opError(503, "指纹配置正在变更或等待恢复，请稍后重试。"))
	}
	if changedNative {
		return rejectRequest(opError(409, "请求期间原生快照发生变化，请重新发起请求。"))
	}
	if err != nil {
		// Without an applied snapshot for this family there is nothing to inject,
		// so a transient lookup failure must not reject model traffic.
		if _, applied := pending.Applied[pending.Context.Family]; !applied {
			return passThrough(req.Headers)
		}
		e.mu.Lock()
		e.stats.Unresolved++
		e.lookupError = "无法确认所选上游提供者，已拒绝指纹处理。"
		e.mu.Unlock()
		return rejectRequest(opError(503, "无法确认所选上游提供者。"))
	}
	selected, exists := pending.Applied[provider]
	if !exists {
		return passThrough(req.Headers)
	}
	if provider == "claude" && (!pending.ClaudeFallback || !claudeMessagesFallback(req)) {
		return passThrough(req.Headers)
	}
	e.mu.Lock()
	e.lookupError = ""
	e.mu.Unlock()
	headers := cloneHeaders(selected.Record.Headers)
	if selected.Native != nil {
		for name := range headers {
			if selected.Native.handles(provider, name, apiKey) {
				delete(headers, name)
			}
		}
	}
	response := pluginapi.RequestInterceptResponse{Headers: httpHeaders(headers), ClearHeaders: sortedKeys(headers)}
	// The title-helper purpose tag is hop-local: classify locally, never forward.
	if singleHeader(req.Headers, titleHelperPurposeHeader) != "" {
		response.ClearHeaders = append(response.ClearHeaders, titleHelperPurposeHeader)
	}
	if provider == "codex" {
		m, err := inspectMetadata(req.Headers, req.Body)
		if err != nil {
			return rejectRequest(err)
		}
		ua := rewriteUserAgent(selected.Record, req.Headers)
		user := "developer"
		plan := pending.Class.identityPlan()
		// Synthesized tui metadata includes one workspace path, so the credential
		// user is needed even when the request itself carried no workspaces.
		_, knownPlatform := rewriteRules[platformOf(ua)]
		synthesizeWorkspace := exists && !pending.TitleHelper && plan.Runtime == sourceDerive && knownPlatform && codexFlavor(ua) == "tui"
		needsUser := exists && (synthesizeWorkspace || (m.header != nil && m.header.workspaces != nil && len(m.header.workspaces.members) > 0) || (m.bodyTurn != nil && m.bodyTurn.workspaces != nil && len(m.bodyTurn.workspaces.members) > 0))
		if needsUser && !configKey && e.credential != nil && index != "" {
			entry, err := e.credential(index)
			if err != nil {
				return rejectRequest(opError(503, "无法读取所选凭证的工作区用户名。"))
			}
			user = credentialWorkspaceUser(entry, selectedID)
		}
		// A caller that is not already identified as Codex still receives the
		// stable Codex identity members when the channel snapshot is complete:
		// the applied installation ID plus identifiers and turn metadata derived
		// from this request. Nothing here is persisted or read from the prompt.
		var fill *codexFill
		if exists && !pending.TitleHelper && plan.fills() {
			fill = buildCodexFill(plan, selected.Record, req, m, pending.Context, pending.Started, user)
		}
		var h http.Header
		var updates map[string]json.RawMessage
		if pending.TitleHelper {
			// The title helper is not a conversation turn: official Codex sends
			// only a thread_source marker, not the full identity members.
			updates = titleMetadataUpdates(m)
		} else {
			h, updates, err = m.rewriteUpdatesWith(selected.Record.TurnMetadata, exists, fill, platformOf(ua), user)
			if err != nil {
				return rejectRequest(err)
			}
		}
		var timeUpdates map[string]json.RawMessage
		var timeResult environmentTime
		if !pending.TitleHelper {
			timing := inspectTimezone(m.bodyRoot, req.SourceFormat)
			timeUpdates, timeResult = timing.rewrite(selected.Record.Timezone, time.Now())
		}
		if len(timeUpdates) > 0 {
			if updates == nil {
				updates = map[string]json.RawMessage{}
			}
			for name, raw := range timeUpdates {
				updates[name] = raw
			}
		}
		var body []byte
		if len(updates) > 0 {
			body = m.bodyRoot.patch(updates)
		}
		for k, v := range h {
			response.Headers[k] = v
			response.ClearHeaders = append(response.ClearHeaders, k)
		}
		if fill != nil {
			// Companion headers official clients always send alongside the turn
			// metadata. Existing inbound values win, because CPA forwards them.
			for k, v := range fill.headers() {
				if singleHeader(req.Headers, k) == "" {
					response.Headers.Set(k, v)
				}
			}
		}
		response.Body = body
		actualBody := body
		if actualBody == nil {
			actualBody = req.Body
		}
		actual, observationErr := inspectMetadataSize(h, actualBody, maxRewrittenMetadataSize)
		result := rewriteObservation{Platform: platformOf(ua), Status: "已处理当前请求的自动规则；后续原生结果以发送前日志为准"}
		for _, turn := range []*turnData{m.header, m.bodyTurn} {
			if turn != nil {
				if exists && turn.workspaces != nil {
					result.Workspaces = max(result.Workspaces, len(turn.workspaces.members))
				}
				if sandbox, ok := turn.fields["sandbox"]; exists && ok {
					result.Sandbox = sandbox
					if sandbox != "none" {
						result.Sandbox = rewriteRules[result.Platform].Sandbox
					}
				}
			}
		}
		e.mu.Lock()
		if p, ok := e.pending[req.RequestID]; ok && p.Context.Attempts == pending.Context.Attempts && p.Started == pending.Started {
			p.Context.Rewrite = nil
			if result.Workspaces > 0 || result.Sandbox != "" {
				p.Context.Rewrite = &result
			}
			if p.ClassObs != nil {
				if model := codexModel(req.Model, m.bodyRoot); model != "" {
					p.ClassObs.Model = boundedText(model, 256)
				}
			}
			e.pending[req.RequestID] = p
			if observation, cached := e.derived.get(p.Context); cached && observationErr == nil && observation.Attempt == pending.Context.Attempts {
				input, output := projectDerived(m), projectDerived(actual)
				observation.AttemptInput, observation.Output = &input, &output
				observation.UserAgent = ua
				observation.User = user
				observation.TimeOutput = &timeResult
				e.derived.put(p.Context, observation)
			}
		}
		e.mu.Unlock()
	}
	e.mu.Lock()
	e.stats.Injected++
	e.mu.Unlock()
	return response
}

const (
	openAICompatibilityProvider = "openai-compatibility"
	openAICompatiblePrefix      = "openai-compatible-"
)

// CPA's StableIDGenerator appends a positive decimal counter to duplicate hashes.
var configKeyToken = regexp.MustCompile(`^[0-9a-f]{12}(-[1-9][0-9]*)?$`)

func configAPIKeyProvider(selectedID string) string {
	lastColon := strings.LastIndexByte(selectedID, ':')
	if lastColon < 0 || !configKeyToken.MatchString(selectedID[lastColon+1:]) {
		return ""
	}
	kind, name, _ := strings.Cut(selectedID[:lastColon], ":")
	switch kind {
	case "claude", "codex", "gemini", "gemini-interactions", "xai", "meta", "vertex":
		if name == "apikey" {
			return kind
		}
	case openAICompatibilityProvider:
		// The synthesizer embeds the normalized name, which can contain colons.
		// Match CPA's OpenAICompatibleProviderKey when recovering the provider.
		if name == "" || name != strings.ToLower(strings.TrimSpace(name)) {
			return ""
		}
		if name == kind || strings.HasPrefix(name, openAICompatiblePrefix) {
			return name
		}
		return openAICompatiblePrefix + name
	}
	return ""
}

// selectedProvider resolves the provider and how the credential authenticates.
// configKey marks a configuration-backed API key, whose entry lives in the
// management configuration; apiKey marks any API-key credential, including a
// file-backed one. CPA v8.1.25 preserves an explicit file auth_kind, and its
// Codex header defaults skip API-key credentials, so the two must not be
// conflated: a file-backed API key is still not a configuration key.
func (e *engine) selectedProvider(selectedID, index string) (provider string, configKey, apiKey bool, err error) {
	// CPA's get_runtime callback omits configuration-backed API keys.
	// Their host-generated IDs explicitly encode the provider; the affinity
	// namespace may be "mixed", and ToFormat alone is not a provider identity.
	if provider := configAPIKeyProvider(selectedID); provider != "" {
		return provider, true, true, nil
	}
	if index == "" || e.lookup == nil {
		return "", false, false, errors.New("missing selected credential")
	}
	// Resolve file-backed credentials on each attempt: an auth file can change
	// provider without changing its path-derived runtime identity.
	var accountType string
	provider, accountType, err = e.lookup(index)
	if err != nil {
		return "", false, false, err
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return "", false, false, errors.New("unknown provider")
	}
	return provider, false, strings.EqualFold(strings.TrimSpace(accountType), "api_key"), nil
}
func (e *engine) complete(req pluginapi.RequestCompletion) {
	e.mu.Lock()
	defer e.mu.Unlock()
	pending, ok := e.pending[req.RequestID]
	if !ok || pending.staleCompletion(req) {
		return
	}
	delete(e.pending, req.RequestID)
	if e.closed {
		e.derived.remove(pending.Context)
		return
	}
	observation := pending.Context
	observation.CompletedAt = req.CompletedAt
	if observation.CompletedAt.IsZero() {
		observation.CompletedAt = time.Now().UTC()
	}
	observation.Outcome = string(req.Outcome)
	if pending.ClassObs != nil && pending.StoreEpoch == e.storeEpoch {
		row := *pending.ClassObs
		row.CompletedAt = observation.CompletedAt
		row.Outcome = observation.Outcome
		if row.Attempts == 0 {
			row.Attempts = observation.Attempts
		}
		e.storeClassObservation(row)
	}
	// Replay stays within one store epoch so a data_path switch or disable takes
	// effect for retries instead of reusing the old frozen configuration.
	if pending.SocketSession != "" && pending.PinnedAuth != "" && !pending.Replayed && req.Outcome == pluginapi.RequestCompletionFailed {
		pending.Context = observation
		e.rememberReplay(req.RequestID, pending)
	}
	if observation.CallerID == "" || pending.StoreEpoch != e.storeEpoch {
		e.derived.remove(observation)
		return
	}
	key := callerFamilyID(observation.CallerID, observation.Family)
	if previous, exists := e.doc.Latest[key]; exists {
		if previous.RequestID != observation.RequestID || !previous.StartedAt.Equal(observation.StartedAt) {
			if !observation.StartedAt.After(previous.StartedAt) {
				e.derived.remove(observation)
				return
			}
			e.derived.remove(previous)
		}
	}
	if _, exists := e.doc.Latest[key]; !exists && len(e.doc.Latest) >= maxRecords {
		var oldest string
		for id, item := range e.doc.Latest {
			if oldest == "" || item.StartedAt.Before(e.doc.Latest[oldest].StartedAt) {
				oldest = id
			}
		}
		e.derived.remove(e.doc.Latest[oldest])
		delete(e.doc.Latest, oldest)
	}
	e.doc.Latest[key] = observation
	e.generation++
}
func (e *engine) expire() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	deadline := now.Add(-24 * time.Hour)
	for id, req := range e.replay {
		if now.Sub(req.Context.CompletedAt) > replayRetention {
			e.derived.remove(req.Context)
			delete(e.replay, id)
		}
	}
	for id, req := range e.pending {
		if req.Started.Before(deadline) {
			e.derived.remove(req.Context)
			delete(e.pending, id)
		}
	}
	changed := false
	for key, item := range e.doc.Classes {
		if item.StartedAt.Before(deadline) {
			delete(e.doc.Classes, key)
			changed = true
		}
	}
	if changed {
		e.generation++
	}
}

// Capture never performs disk IO. Serializing persistence prevents an older flush
// from overwriting a successfully saved manual selection.
func (e *engine) flush() {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.mu.Lock()
	if e.loadBlocked || e.generation == e.saved {
		e.mu.Unlock()
		return
	}
	doc, generation, path := cloneDocument(e.doc), e.generation, e.cfg.DataPath
	e.mu.Unlock()
	err := saveDocument(path, doc, e.write)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.lastError = "数据保存失败；采集继续保留在内存中，将自动重试。"
		return
	}
	e.saved = generation
	if strings.HasPrefix(e.lastError, "数据保存失败") {
		e.lastError = ""
	}
}

type operationError struct {
	Status  int
	Message string
}

func (e *operationError) Error() string        { return e.Message }
func opError(status int, message string) error { return &operationError{status, message} }

func (e *engine) mutate(action string, ids []string, family string) error {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.mu.Lock()
	if e.loadBlocked || e.closed {
		e.mu.Unlock()
		return opError(503, "数据文件不可用，无法保存操作。")
	}
	doc, path := cloneDocument(e.doc), e.cfg.DataPath
	deleteStarted := time.Now().UTC()
	e.mu.Unlock()
	switch action {
	case "apply":
		if len(ids) != 1 || !validID(ids[0]) {
			return opError(400, "请选择一条记录。")
		}
		r, exists := doc.Records[ids[0]]
		if !exists {
			return opError(404, "记录不存在，请刷新。")
		}
		family = r.Family
		enabled, err := configurationEnabled(r)
		if err != nil {
			return err
		}
		s := collectedSnapshot(r)
		s.AppliedAt = time.Now().UTC()
		if enabled {
			doc.Applied[family] = s
		} else {
			delete(doc.Applied, family)
		}
	case "delete":
		if len(ids) == 0 || len(ids) > maxRecords {
			return opError(400, "请选择需要删除的记录。")
		}
		for _, id := range ids {
			if !validID(id) {
				return opError(400, "记录标识不合法。")
			}
			delete(doc.Records, id)
		}
	case "disable":
		if !validFamily(family) {
			return opError(400, "未知渠道。")
		}
		delete(doc.Applied, family)
	default:
		return opError(400, "未知操作。")
	}
	if err := saveDocument(path, doc, e.write); err != nil {
		e.mu.Lock()
		e.lastError = "操作未保存，当前启用快照保持不变。"
		e.mu.Unlock()
		return opError(500, "保存失败，操作未生效。")
	}
	e.mu.Lock()
	// Observations may have arrived during the write. Preserve those in memory
	// and let the next flush persist them together with this committed selection.
	if action == "delete" {
		for _, id := range ids {
			// A same-content request observed during the save is a new collection.
			if current, ok := e.doc.Records[id]; ok && !current.LastSeen.After(deleteStarted) {
				delete(e.doc.Records, id)
			}
		}
	} else {
		e.doc.Applied = doc.Applied
	}
	e.generation++
	e.lastError = ""
	e.mu.Unlock()
	return nil
}

func (e *engine) reconfigure(cfg config) error {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if (cfg.DataPath != e.cfg.DataPath || cfg.ManagementBaseURL != e.cfg.ManagementBaseURL) && hasNativeBackups(e.doc) {
		return errors.New("cannot switch data_path or management_base_url while native backups remain; disable applied configurations and recover unfinished operations first")
	}
	if cfg.DataPath != e.cfg.DataPath || e.loadBlocked {
		if !e.loadBlocked && e.generation != e.saved {
			if err := saveDocument(e.cfg.DataPath, e.doc, e.write); err != nil {
				return errors.New("cannot switch data_path: current data could not be saved")
			}
		}
		doc, err := loadDocument(cfg.DataPath)
		if err != nil {
			return errors.New("cannot load data_path: " + err.Error())
		}
		// A new path with no prior file is saved by the next flush.
		e.doc, e.generation, e.saved, e.loadBlocked = doc, 1, 0, false
		e.storeEpoch++
		e.derived = derivedCache{}
		e.lastError = ""
	}
	e.cfg = cfg
	return nil
}

func cloneRecord(r record) record {
	r.Headers = cloneHeaders(r.Headers)
	r.TurnMetadata = cloneHeaders(r.TurnMetadata)
	return r
}
func cloneSnapshots(in map[string]snapshot) map[string]snapshot {
	out := make(map[string]snapshot, len(in))
	for k, s := range in {
		s.Record = cloneRecord(s.Record)
		s.Source = cloneSource(s.Source)
		s.Native = cloneNative(s.Native)
		out[k] = s
	}
	return out
}

// Native plans are immutable after publication. In-flight requests share that
// plan instead of copying all credential backups for every model request.
func freezeSnapshots(in map[string]snapshot) map[string]snapshot {
	out := make(map[string]snapshot, len(in))
	for family, s := range in {
		s.Record = cloneRecord(s.Record)
		out[family] = s
	}
	return out
}
func cloneDocument(d document) document {
	out := document{Format: d.Format, Version: d.Version, Records: make(map[string]record, len(d.Records)), Applied: cloneSnapshots(d.Applied), Latest: make(map[string]requestContext, len(d.Latest)), Classes: make(map[string]classObservation, len(d.Classes))}
	out.Gatekeeper = d.Gatekeeper
	out.Recovery = cloneChanges(d.Recovery)
	for k, r := range d.Records {
		out.Records[k] = cloneRecord(r)
	}
	for k, r := range d.Latest {
		out.Latest[k] = cloneRequestContext(r)
	}
	for k, r := range d.Classes {
		out.Classes[k] = r
	}
	return out
}
