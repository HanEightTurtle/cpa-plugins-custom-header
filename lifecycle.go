package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const replayRetention = time.Minute

func excludedCredential(metadata map[string]any, id string) bool {
	if id == "" {
		return false
	}
	switch ids := metadata["excluded_auth_ids"].(type) {
	case []any:
		for _, entry := range ids {
			if entry == id {
				return true
			}
		}
	case []string:
		for _, entry := range ids {
			if entry == id {
				return true
			}
		}
	}
	return false
}

func (p pendingRequest) staleCompletion(req pluginapi.RequestCompletion) bool {
	if p.SocketSession == "" {
		return false
	}
	if socket, _ := req.Metadata["execution_session_id"].(string); socket != "" && socket != p.SocketSession {
		return true
	}
	if p.Replayed {
		if pinned, _ := req.Metadata["pinned_auth_id"].(string); pinned != "" && pinned == p.PinnedAuth {
			return true
		}
	}
	return !req.CompletedAt.IsZero() && req.CompletedAt.Before(p.Before)
}

func (e *engine) rememberReplay(id string, pending pendingRequest) {
	if len(e.replay) >= maxPendingRequests {
		var oldest string
		for id, p := range e.replay {
			if oldest == "" || p.Context.CompletedAt.Before(e.replay[oldest].Context.CompletedAt) {
				oldest = id
			}
		}
		delete(e.replay, oldest)
	}
	e.replay[id] = pending
}

func claudeNativeCandidate(headers http.Header) bool {
	for name, values := range headers {
		if strings.EqualFold(name, "X-App") {
			for _, app := range values {
				switch strings.ToLower(strings.TrimSpace(app)) {
				case "cli", "cli-bg":
					return true
				}
			}
		}
	}
	return false
}

// CPA identifies native client and helper shapes using both headers and body.
// Keep the fallback on ordinary Messages requests with no such signals.
func claudeMessagesFallback(req pluginapi.RequestInterceptRequest) bool {
	if req.Metadata["request_path"] != "/v1/messages" || claudeNativeCandidate(req.Headers) ||
		singleHeader(req.Headers, "X-Stainless-Helper-Method") != "" {
		return false
	}
	if len(req.Body) == 0 {
		return true
	}
	if !json.Valid(req.Body) {
		return false
	}
	body := ojson.NewDoc(req.Body)
	return !claudeQuotaProbe(body) && !claudeTitleHelper(body)
}

func claudeQuotaProbe(body *ojson.Doc) bool {
	if body.Get("max_tokens").Int() != 1 || len(body.Get("tools").Array()) > 0 {
		return false
	}
	messages := body.Get("messages").Array()
	if len(messages) == 0 {
		return true
	}
	if len(messages) != 1 || messages[0].Get("role").String() != "user" {
		return false
	}
	isProbeText := func(text string) bool {
		switch strings.TrimSpace(text) {
		case "quota", "test", ".", "probe":
			return true
		}
		return false
	}
	content := messages[0].Get("content")
	if content.Type == ojson.String {
		return isProbeText(content.String())
	}
	count, match := 0, false
	for _, part := range content.Array() {
		text := strings.TrimSpace(part.Get("text").String())
		if strings.Contains(text, "<system-reminder>") {
			continue
		}
		count++
		match = match || isProbeText(text) || text == "Hi" && part.Get("cache_control").Exists()
	}
	return count == 1 && match
}

func claudeTitleHelper(body *ojson.Doc) bool {
	props := body.Get("output_config.format.schema.properties")
	structured := props.Exists()
	if structured && (!props.Get("title").Exists() || len(props.Map()) != 1) {
		return false
	}
	isTitlePrompt := func(text string) bool {
		return strings.Contains(text, "naming a coding session") || strings.Contains(text, "Return a short title") ||
			strings.Contains(text, "Write the title in the predominant language") || structured && strings.Contains(text, "<session>")
	}
	matches := func(content ojson.Result) bool {
		if content.Type == ojson.String {
			return isTitlePrompt(content.String())
		}
		for _, part := range content.Array() {
			if isTitlePrompt(part.Get("text").String()) {
				return true
			}
		}
		return false
	}
	if matches(body.Get("system")) {
		return true
	}
	for _, msg := range body.Get("messages").Array() {
		if (structured || msg.Get("role").String() == "system") && matches(msg.Get("content")) {
			return true
		}
	}
	return false
}
