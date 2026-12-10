package main

import (
	"errors"
	"strings"
	"time"
)

// Request context is independent of immutable records and enabled snapshots.
// Only allowlisted input headers and non-secret routing identifiers are retained.
type requestContext struct {
	CallerID             string              `json:"caller_id"`
	Family               string              `json:"family"`
	RecordID             string              `json:"record_id"`
	Headers              map[string]string   `json:"headers"`
	TurnMetadata         map[string]string   `json:"turn_metadata,omitempty"`
	Timezone             string              `json:"timezone,omitempty"`
	TimezoneCaptured     bool                `json:"timezone_captured,omitempty"`
	Rewrite              *rewriteObservation `json:"rewrite,omitempty"`
	RequestID            string              `json:"request_id"`
	TraceID              string              `json:"trace_id"`
	StartedAt            time.Time           `json:"started_at"`
	CompletedAt          time.Time           `json:"completed_at"`
	Provider             string              `json:"provider"`
	AuthID               string              `json:"auth_id"`
	AuthIndex            string              `json:"auth_index"`
	Model                string              `json:"model"`
	SourceFormat         string              `json:"source_format"`
	ToFormat             string              `json:"to_format"`
	Stream               bool                `json:"stream"`
	ClaudeNativePossible bool                `json:"claude_native_possible"`
	ClaudeProtected      bool                `json:"claude_protected,omitempty"`
	Attempts             int                 `json:"attempts"`
	AppliedRecordID      string              `json:"applied_record_id,omitempty"`
	Outcome              string              `json:"outcome"`
}
type rewriteObservation struct {
	Platform   string `json:"platform"`
	Workspaces int    `json:"workspaces"`
	Sandbox    string `json:"sandbox,omitempty"`
	Status     string `json:"status"`
}

func boundedText(s string, max int) string {
	if len(s) > max || strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	return s
}

func cloneRequestContext(r requestContext) requestContext {
	r.Headers = cloneHeaders(r.Headers)
	r.TurnMetadata = cloneHeaders(r.TurnMetadata)
	if r.Rewrite != nil {
		copy := *r.Rewrite
		r.Rewrite = &copy
	}
	return r
}

func validateContext(key string, r requestContext) error {
	h, err := filterHeaderValues(r.Family, httpHeaders(r.Headers))
	zone, zoneErr := normalizeTimezone(r.Family, r.Timezone)
	if zoneErr != nil || zone != r.Timezone || r.Timezone != "" && !r.TimezoneCaptured || r.TimezoneCaptured && r.Family != "codex" || err != nil || r.Family != "claude" && len(h) == 0 || !validID(r.CallerID) || !validProjection(r.TurnMetadata, r.Family) || key != callerFamilyID(r.CallerID, r.Family) || len(h) != len(r.Headers) || r.RecordID != featureRecordID(r.CallerID, r.Family, h, r.TurnMetadata, r.Timezone) {
		return errors.New("invalid request context identity")
	}
	for _, s := range []string{r.RequestID, r.TraceID, r.Provider, r.AuthID, r.AuthIndex, r.Model, r.SourceFormat, r.ToFormat, r.Outcome} {
		if boundedText(s, 512) != s {
			return errors.New("invalid request context text")
		}
	}
	if r.StartedAt.IsZero() || r.CompletedAt.Before(r.StartedAt) || r.Attempts < 0 || (r.AppliedRecordID != "" && !validID(r.AppliedRecordID)) {
		return errors.New("invalid request context timing")
	}
	if r.Rewrite != nil {
		sandboxValid := r.Rewrite.Sandbox == "" || r.Rewrite.Sandbox == "none"
		for _, rule := range rewriteRules {
			sandboxValid = sandboxValid || r.Rewrite.Sandbox == rule.Sandbox
		}
		if r.Rewrite.Workspaces < 0 || r.Rewrite.Workspaces > maxWorkspaces || boundedText(r.Rewrite.Platform, 32) != r.Rewrite.Platform || !sandboxValid || boundedText(r.Rewrite.Status, 256) != r.Rewrite.Status {
			return errors.New("invalid rewrite result")
		}
	}
	return nil
}
