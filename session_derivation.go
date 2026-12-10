package main

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// sessionPolicy lists the inbound places a caller may carry the session token,
// in priority order, then the caller-scope fallback used when none is present.
// The zero policy derives nothing: an official client speaks for itself.
type sessionPolicy struct {
	PromptCacheKey bool
	SessionHeader  bool
	ThreadHeader   bool
	ClientRequest  bool
	ScopeFallback  bool
}

// derivedSessionPolicy is the normalization table for synthetic callers. The
// body prompt_cache_key leads because CPA derives the upstream cache key from
// it; a header-only caller falls through to the session headers.
var derivedSessionPolicy = sessionPolicy{
	PromptCacheKey: true,
	SessionHeader:  true,
	ThreadHeader:   true,
	ClientRequest:  true,
	ScopeFallback:  true,
}

func (c clientClass) sessionPolicy() sessionPolicy {
	if !c.needsCodexFill() {
		return sessionPolicy{}
	}
	return derivedSessionPolicy
}

// derive returns the normalized session id for one request, or "" when the
// policy has no usable source. The first non-empty normalized value wins.
func (p sessionPolicy) derive(req pluginapi.RequestInterceptRequest, m metadataInput, context requestContext) string {
	if p.PromptCacheKey {
		if session := normalizeSession(promptCacheKey(m.bodyRoot)); session != "" {
			return session
		}
	}
	if p.SessionHeader {
		if session := normalizeSession(singleHeader(req.Headers, "Session-Id")); session != "" {
			return session
		}
	}
	if p.ThreadHeader {
		if session := normalizeSession(singleHeader(req.Headers, "Thread-Id")); session != "" {
			return session
		}
	}
	if p.ClientRequest {
		if session := normalizeSession(singleHeader(req.Headers, "X-Client-Request-Id")); session != "" {
			return session
		}
	}
	if !p.ScopeFallback {
		return ""
	}
	scope := strings.TrimSpace(req.CallerScope)
	if scope == "" {
		if value, ok := req.Metadata["caller_scope"].(string); ok {
			scope = strings.TrimSpace(value)
		}
	}
	if scope == "" {
		scope = context.CallerID
	}
	if scope == "" {
		return ""
	}
	return uuidV5("caller\x00" + scope)
}
