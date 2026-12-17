package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// Only controlled leaves are journalled. Configuration documents and credential
// tokens are request-local and are never saved in the plugin store.
type nativeChange struct {
	Kind                string          `json:"kind"` // config, apikey
	Family              string          `json:"family"`
	AuthIndex           string          `json:"auth_index,omitempty"`
	Path                []string        `json:"path"`
	Before              json.RawMessage `json:"before,omitempty"`
	After               json.RawMessage `json:"after,omitempty"`
	MissingParents      []int           `json:"missing_parents,omitempty"`
	NullParents         []int           `json:"null_parents,omitempty"`
	AfterMissingParents []int           `json:"after_missing_parents,omitempty"`
	AfterNullParents    []int           `json:"after_null_parents,omitempty"`
}
type nativeState struct {
	Changes []nativeChange `json:"changes"`
	// Global is retained for stored-state compatibility. Codex header defaults
	// are supplied per request by the callback and are no longer written here.
	Global  map[string]bool `json:"global"`
	Status  string          `json:"status"`
	Message string          `json:"message"`
}

func cloneChanges(in []nativeChange) []nativeChange {
	if len(in) == 0 {
		return nil
	}
	raw, _ := json.Marshal(in)
	var out []nativeChange
	_ = json.Unmarshal(raw, &out)
	return out
}
func cloneNative(in *nativeState) *nativeState {
	if in == nil {
		return nil
	}
	raw, _ := json.Marshal(in)
	var out nativeState
	_ = json.Unmarshal(raw, &out)
	return &out
}
func decodeConfig(raw []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var doc map[string]any
	if d.Decode(&doc) != nil || doc == nil {
		return nil, opError(502, "CPA 配置格式无法识别。")
	}
	return doc, nil
}
func copyObject(in map[string]any) map[string]any {
	raw, _ := json.Marshal(in)
	out, _ := decodeConfig(raw)
	return out
}
func leaf(root map[string]any, path []string) json.RawMessage {
	for i, name := range path {
		v, ok := root[name]
		if !ok {
			return nil
		}
		if i == len(path)-1 {
			raw, _ := json.Marshal(v)
			return raw
		}
		root = object(v)
		if root == nil {
			return nil
		}
	}
	return nil
}
func sameJSON(a, b json.RawMessage) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	var x, y any
	da := json.NewDecoder(bytes.NewReader(a))
	da.UseNumber()
	db := json.NewDecoder(bytes.NewReader(b))
	db.UseNumber()
	return da.Decode(&x) == nil && db.Decode(&y) == nil && reflect.DeepEqual(x, y)
}
func missingParents(root map[string]any, path []string) []int {
	var out []int
	for i, name := range path[:len(path)-1] {
		child := object(root[name])
		if _, present := root[name]; !present {
			out = append(out, i+1)
		}
		root = child
	}
	return out
}
func nullParents(root map[string]any, path []string) []int {
	var out []int
	for i, name := range path[:len(path)-1] {
		v, present := root[name]
		if present && v == nil {
			out = append(out, i+1)
		}
		root = object(v)
	}
	return out
}
func putLeaf(root map[string]any, path []string, raw json.RawMessage, prune, nulls []int) error {
	current := root
	for _, name := range path[:len(path)-1] {
		child := object(current[name])
		if child == nil {
			if v, exists := current[name]; exists && v != nil {
				return opError(409, "原生配置目标父字段不是对象。")
			}
			child = map[string]any{}
			current[name] = child
		}
		current = child
	}
	if raw == nil {
		delete(current, path[len(path)-1])
	} else {
		var v any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&v) != nil {
			return errors.New("invalid native value")
		}
		current[path[len(path)-1]] = v
	}
	for i := len(prune) - 1; i >= 0; i-- {
		depth := prune[i]
		parent := root
		for _, key := range path[:depth-1] {
			parent = object(parent[key])
		}
		if child := object(parent[path[depth-1]]); child != nil && len(child) == 0 {
			delete(parent, path[depth-1])
		}
	}
	for i := len(nulls) - 1; i >= 0; i-- {
		depth := nulls[i]
		parent := root
		for _, key := range path[:depth-1] {
			parent = object(parent[key])
		}
		if parent != nil {
			if child := object(parent[path[depth-1]]); child != nil && len(child) == 0 {
				parent[path[depth-1]] = nil
			}
		}
	}
	return nil
}

// errNativeTargetGone marks a journal target that no longer exists. Recovery
// treats it as already undone instead of wedging every later operation.
var errNativeTargetGone = errors.New("native target no longer exists")

func apiKeyObject(doc map[string]any, family, index string) (map[string]any, error) {
	groups, _ := nestedValue(doc, "api-keys", family).([]any)
	var found map[string]any
	for _, raw := range groups {
		keys, _ := object(raw)["keys"].([]any)
		for _, item := range keys {
			key := object(item)
			if textAt(key, "auth_index") == index || textAt(key, "auth-index") == index {
				if found != nil {
					return nil, opError(409, "凭证标识重复。")
				}
				found = key
			}
		}
	}
	if found == nil {
		return nil, errNativeTargetGone
	}
	return found, nil
}

type nativeBundle struct {
	config         map[string]any
	etag           string
	versionWarning string
}

func (b nativeBundle) root(c nativeChange) (map[string]any, error) {
	switch c.Kind {
	case "config":
		return b.config, nil
	case "apikey":
		return apiKeyObject(b.config, c.Family, c.AuthIndex)
	}
	return nil, opError(409, "目标原生设置不可用，无法恢复。")
}

// nativeBundle reads the management configuration that native writes target.
// It never enumerates or stores credentials or authentication files.
func (e *engine) nativeBundle(auth http.Header) (nativeBundle, error) {
	b := nativeBundle{}
	raw, h, err := e.managementRead(auth, "/v8/management/config", 8<<20)
	if err != nil {
		return b, err
	}
	if b.versionWarning, err = checkCPAVersion(h.Get("X-CPA-VERSION")); err != nil {
		return b, err
	}
	b.etag = h.Get("ETag")
	if b.etag == "" {
		return b, opError(409, "CPA 未提供配置 ETag，无法安全写入。")
	}
	b.config, err = decodeConfig(raw)
	if err != nil {
		return b, err
	}
	return b, nil
}
func cloneBundle(b nativeBundle) nativeBundle {
	return nativeBundle{config: copyObject(b.config), etag: b.etag, versionWarning: b.versionWarning}
}
func applyChange(b nativeBundle, c nativeChange, reverse, tolerant bool) error {
	root, err := b.root(c)
	if err != nil {
		return err
	}
	expected, target := c.Before, c.After
	prune, nulls := c.AfterMissingParents, c.AfterNullParents
	if reverse {
		expected, target = c.After, c.Before
		prune = c.MissingParents
		nulls = c.NullParents
	}
	current := leaf(root, c.Path)
	if tolerant && sameJSON(current, target) {
		return putLeaf(root, c.Path, target, prune, nulls)
	}
	if !sameJSON(current, expected) {
		return opError(409, "插件管理的原生字段已被外部修改；请恢复该字段后重试，避免覆盖外部改动。")
	}
	return putLeaf(root, c.Path, target, prune, nulls)
}

// nonEmptyNativeValue reports whether a native leaf currently holds a value
// worth warning about before the plugin deletes it. Missing, null and blank
// strings are already empty.
func nonEmptyNativeValue(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return true
	}
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	default:
		return true
	}
}
func pruneEmptyAncestors(root map[string]any, path []string) {
	for depth := len(path) - 1; depth >= 1; depth-- {
		parent := root
		found := true
		for _, key := range path[:depth-1] {
			parent = object(parent[key])
			if parent == nil {
				found = false
				break
			}
		}
		if !found {
			return
		}
		key := path[depth-1]
		child, isObject := parent[key].(map[string]any)
		if !isObject || len(child) != 0 {
			return
		}
		delete(parent, key)
	}
}
func addNativeChange(b nativeBundle, n *nativeState, c nativeChange, v any) error {
	root, err := b.root(c)
	if err != nil {
		return err
	}
	c.Before = leaf(root, c.Path)
	c.MissingParents = missingParents(root, c.Path)
	c.NullParents = nullParents(root, c.Path)
	if v == nil {
		// Deleting an absent leaf is a no-op and must not create empty parents.
		if c.Before == nil {
			return nil
		}
		c.After = nil
	} else {
		c.After, _ = json.Marshal(v)
	}
	if err := putLeaf(root, c.Path, c.After, nil, nil); err != nil {
		return err
	}
	if v == nil {
		pruneEmptyAncestors(root, c.Path)
	}
	n.Changes = append(n.Changes, c)
	return nil
}

var codexNativeHeaderDefaultPaths = [][]string{
	{"oauth", "providers", "codex", "header-defaults", "user-agent"},
	{"oauth", "providers", "codex", "header-defaults", "beta-features"},
}

func codexNativeHeaderDefaultWarnings(doc map[string]any) []string {
	var warnings []string
	for _, path := range codexNativeHeaderDefaultPaths {
		if nonEmptyNativeValue(leaf(doc, path)) {
			name := strings.Join(path, ".")
			warnings = append(warnings, name+" 非空，应用快照会删除 "+name+"。")
		}
	}
	return warnings
}

func planNative(b nativeBundle, r record) (*nativeState, error) {
	enabled, err := configurationEnabled(r)
	if err != nil || !enabled {
		return nil, err
	}
	n := &nativeState{Global: map[string]bool{}, Status: "saved", Message: "原生配置已保存；CPA 热重载异步完成，出站值请参考发送前日志。"}
	if r.Family != "codex" {
		// Claude header defaults remain native configuration writes.
		for _, name := range sortedKeys(r.Headers) {
			field := defaultFields[name]
			if field == "" {
				continue
			}
			prefix := []string{"upstream", r.Family, "header-defaults"}
			if err := addNativeChange(b, n, nativeChange{Kind: "config", Family: r.Family, Path: append(prefix, field)}, r.Headers[name]); err != nil {
				return nil, err
			}
			n.Global[name] = true
		}
	}
	if r.Family == "codex" {
		// Codex identity headers are supplied per request by after() instead of
		// CPA header-defaults: native defaults take precedence over the callback
		// and would overwrite the per-client values. Remove any existing shared
		// Codex header defaults so CPA cannot fall back to them.
		for _, path := range codexNativeHeaderDefaultPaths {
			if err := addNativeChange(b, n, nativeChange{Kind: "config", Family: r.Family, Path: path}, nil); err != nil {
				return nil, err
			}
		}
		if err := addNativeChange(b, n, nativeChange{Kind: "config", Family: r.Family, Path: []string{"upstream", "codex", "disable-codex-cloaking"}}, true); err != nil {
			return nil, err
		}
		// Existing API-key switches live in the CPA config and can override the
		// global setting. Coordinate those switches without touching headers.
		groups, _ := nestedValue(b.config, "api-keys", r.Family).([]any)
		for _, group := range groups {
			keys, _ := object(group)["keys"].([]any)
			for _, item := range keys {
				index := textAt(item, "auth_index")
				if index == "" {
					index = textAt(item, "auth-index")
				}
				if index == "" {
					// CPA removes codex keys without an index from its runtime
					// view, so there is no per-key switch to coordinate.
					continue
				}
				c := nativeChange{Kind: "apikey", Family: r.Family, AuthIndex: index, Path: []string{"disable-codex-cloaking"}}
				if err := addNativeChange(b, n, c, true); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(n.Changes) == 0 {
		n.Message = "配置已保存并启用；没有需要写入的原生字段。"
	}
	return n, nil
}
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
func changeKey(c nativeChange) string {
	return c.Kind + "\x00" + c.Family + "\x00" + c.AuthIndex + "\x00" + strings.Join(c.Path, "\x00")
}
func transactionChanges(before, after nativeBundle, candidates []nativeChange) ([]nativeChange, error) {
	seen := map[string]bool{}
	out := []nativeChange{}
	for _, c := range candidates {
		key := changeKey(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		a, err := before.root(c)
		if errors.Is(err, errNativeTargetGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		b, err := after.root(c)
		if errors.Is(err, errNativeTargetGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		c.Before = leaf(a, c.Path)
		c.After = leaf(b, c.Path)
		c.MissingParents = missingParents(a, c.Path)
		c.NullParents = nullParents(a, c.Path)
		c.AfterMissingParents = missingParents(b, c.Path)
		c.AfterNullParents = nullParents(b, c.Path)
		if !sameJSON(c.Before, c.After) {
			out = append(out, c)
		}
	}
	return out, nil
}
func (e *engine) writeBundle(auth http.Header, before, after nativeBundle, changes []nativeChange) error {
	if len(changes) == 0 {
		return nil
	}
	for _, c := range changes {
		if c.Kind != "config" && c.Kind != "apikey" {
			return opError(409, "不支持的原生设置类型。")
		}
	}
	raw, _ := json.Marshal(after.config)
	_, _, err := e.managementCall(auth, http.MethodPut, "/v8/management/config", raw, before.etag, 8<<20)
	return err
}

// Recovery accepts the old or written value at each touched leaf, or its final
// baseline when an interrupted journal is retried. Unrelated external values conflict.
func (e *engine) restoreNative(auth http.Header, changes []nativeChange) (string, error) {
	if len(changes) == 0 {
		return "", nil
	}
	b, err := e.nativeBundle(auth)
	if err != nil {
		return "", err
	}
	original := cloneBundle(b)
	baselines := map[string]nativeChange{}
	for _, c := range changes {
		if _, exists := baselines[changeKey(c)]; !exists {
			baselines[changeKey(c)] = c
		}
	}
	for i := len(changes) - 1; i >= 0; i-- {
		c := changes[i]
		root, err := b.root(c)
		if errors.Is(err, errNativeTargetGone) {
			continue
		}
		if err != nil {
			return "", err
		}
		if baseline := baselines[changeKey(c)]; sameJSON(leaf(root, c.Path), baseline.Before) {
			c = baseline
		}
		if err := applyChange(b, c, true, true); err != nil {
			return "", err
		}
	}
	undo, err := transactionChanges(original, b, changes)
	if err != nil {
		return "", err
	}
	return b.versionWarning, e.writeBundle(auth, original, b, undo)
}
func (e *engine) nativeMutate(auth http.Header, action, id, family string) (warning string, err error) {
	return e.nativeMutateConfiguration(auth, action, id, family, nil)
}

func (e *engine) nativeMutateConfiguration(auth http.Header, action, id, family string, draft *configurationDraft) (warning string, err error) {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.mu.Lock()
	if e.closed || e.loadBlocked {
		e.mu.Unlock()
		return "", opError(503, "插件数据不可用。")
	}
	doc, path := cloneDocument(e.doc), e.cfg.DataPath
	e.transition = true
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.transition = false; e.mu.Unlock() }()
	var r record
	var selected snapshot
	if action == "apply" {
		if draft != nil {
			selected, err = prepareConfiguration(doc, *draft)
			if err != nil {
				return "", err
			}
		} else {
			original, ok := doc.Records[id]
			if !validID(id) || !ok {
				return "", opError(404, "记录不存在，请刷新。")
			}
			selected = collectedSnapshot(original)
		}
		r = selected.Record
		family = r.Family
		enabled, err := configurationEnabled(r)
		if err != nil {
			return "", err
		}
		if !enabled {
			action = "disable"
		}
	} else if action != "recover" && (action != "disable" || !validFamily(family)) {
		return "", opError(400, "未知操作或渠道。")
	}
	if len(doc.Recovery) > 0 {
		if action != "recover" {
			return "", opError(503, "请先使用“恢复未完成操作”。")
		}
		// Persist the recovery journal before touching native state.
		if err := saveDocument(path, doc, e.write); err != nil {
			return "", opError(500, "恢复日志保存失败，未修改 CPA。")
		}
		if warning, err = e.restoreNative(auth, doc.Recovery); err != nil {
			return "", opError(409, "上次原生操作需要恢复，但恢复失败："+err.Error())
		}
		doc.Recovery = nil
		if err := saveDocument(path, doc, e.write); err != nil {
			return "", opError(500, "原生设置已恢复，但恢复状态保存失败。")
		}
		e.mu.Lock()
		e.doc.Recovery = nil
		e.mu.Unlock()
	}
	if action == "recover" {
		return warning, nil
	}
	old := doc.Applied[family].Native
	var previous []nativeChange
	if old != nil {
		previous = old.Changes
	}
	if action == "disable" && len(previous) == 0 {
		// Nothing was written to CPA: disable is a local state change and must
		// not depend on a live management API.
		delete(doc.Applied, family)
		doc.Recovery = nil
		if err := saveDocument(path, doc, e.write); err != nil {
			return "", opError(500, "快照保存失败，未停用配置。")
		}
		e.mu.Lock()
		e.doc.Applied = doc.Applied
		e.doc.Recovery = nil
		e.generation++
		e.lastError = ""
		e.mu.Unlock()
		return "", nil
	}
	b, err := e.nativeBundle(auth)
	if err != nil {
		return "", err
	}
	initial := cloneBundle(b)
	for i := len(previous) - 1; i >= 0; i-- {
		if err := applyChange(b, previous[i], true, false); err != nil && !errors.Is(err, errNativeTargetGone) {
			return "", err
		}
	}
	var next *nativeState
	candidates := append([]nativeChange{}, previous...)
	if action == "apply" {
		next, err = planNative(b, r)
		if err != nil {
			return "", err
		}
		candidates = append(candidates, next.Changes...)
	}
	changes, err := transactionChanges(initial, b, candidates)
	if err != nil {
		return "", err
	}
	// Write-ahead journal makes a process crash recoverable without auth secrets.
	doc.Recovery = changes
	if err := saveDocument(path, doc, e.write); err != nil {
		return "", opError(500, "原生操作日志保存失败，未修改 CPA。")
	}
	e.mu.Lock()
	e.doc.Recovery = cloneChanges(changes)
	e.mu.Unlock()
	rollback := func(cause error) error {
		if _, err := e.restoreNative(auth, changes); err != nil {
			return opError(503, "原生操作失败且恢复未完成；已阻止请求，请使用“恢复未完成操作”后重试。")
		}
		doc.Recovery = nil
		if err := saveDocument(path, doc, e.write); err != nil {
			return opError(503, "原生设置已回滚，但恢复状态未保存，请重试恢复操作。")
		}
		e.mu.Lock()
		e.doc.Recovery = nil
		e.mu.Unlock()
		return cause
	}
	if err := e.writeBundle(auth, initial, b, changes); err != nil {
		return "", rollback(err)
	}
	previousApplied := cloneSnapshots(doc.Applied)
	if action == "apply" {
		selected.AppliedAt, selected.Native = time.Now().UTC(), next
		doc.Applied[family] = selected
	} else {
		delete(doc.Applied, family)
	}
	doc.Recovery = nil
	if err := saveDocument(path, doc, e.write); err != nil {
		doc.Applied = previousApplied
		return "", rollback(opError(500, "快照保存失败，已回滚原生设置。"))
	}
	e.mu.Lock()
	e.doc.Applied = doc.Applied
	e.doc.Recovery = nil
	e.generation++
	e.lastError = ""
	e.mu.Unlock()
	return b.versionWarning, nil
}

func validateNativeDocument(d document) error {
	all := append([]nativeChange{}, d.Recovery...)
	for _, s := range d.Applied {
		if s.Native == nil {
			continue
		}
		for _, c := range s.Native.Changes {
			if c.Family != s.Record.Family {
				return errors.New("invalid active native backup")
			}
		}
		all = append(all, s.Native.Changes...)
	}
	if len(all) > 100000 {
		return errors.New("too many native backups")
	}
	for _, c := range all {
		if !validFamily(c.Family) || len(c.Path) == 0 || len(c.Path) > 5 || len(c.AuthIndex) > 256 {
			return errors.New("invalid native backup")
		}
		valid := false
		switch c.Kind {
		case "config":
			p := c.Path
			if len(p) >= 3 && p[0] == "upstream" && p[1] == c.Family {
				p = p[2:]
			} else if len(p) >= 4 && p[0] == "oauth" && p[1] == "providers" && p[2] == c.Family {
				p = p[3:]
			} else {
				return errors.New("invalid native scope")
			}
			valid = len(p) == 1 && p[0] == "disable-codex-cloaking" && c.Family == "codex"
			if len(p) == 2 && p[0] == "header-defaults" {
				for _, field := range defaultFields {
					valid = valid || p[1] == field
				}
			}
		case "apikey":
			valid = c.AuthIndex != "" && c.Family == "codex" && len(c.Path) == 1 && c.Path[0] == "disable-codex-cloaking"
		}
		if !valid || len(c.Before) > 16384 || len(c.After) > 16384 || c.Before != nil && !json.Valid(c.Before) || c.After != nil && !json.Valid(c.After) {
			return errors.New("invalid native field backup")
		}
		depths := append(append(append(append([]int{}, c.MissingParents...), c.NullParents...), c.AfterMissingParents...), c.AfterNullParents...)
		for _, depth := range depths {
			if depth < 1 || depth >= len(c.Path) {
				return errors.New("invalid native parent backup")
			}
		}
	}
	return nil
}

func hasNativeBackups(d document) bool {
	if len(d.Recovery) > 0 {
		return true
	}
	for _, s := range d.Applied {
		if s.Native != nil && len(s.Native.Changes) > 0 {
			return true
		}
	}
	return false
}
