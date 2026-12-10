package main

import (
	"errors"
	"net/http"
	"sort"
	"time"
)

// classObservation is the latest model request from a caller class that has no
// identity family (DSH today). It is display-only: it never becomes a snapshot,
// never receives an applied identity, and never touches native configuration.
type classObservation struct {
	Class           clientClass `json:"class"`
	CallerID        string      `json:"caller_id"`
	KeyLabel        string      `json:"key_label"`
	UserAgent       string      `json:"user_agent"`
	Originator      string      `json:"originator,omitempty"`
	SessionToken    string      `json:"session_token,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	Provider        string      `json:"provider,omitempty"`
	Model           string      `json:"model,omitempty"`
	ToFormat        string      `json:"to_format,omitempty"`
	StartedAt       time.Time   `json:"started_at"`
	CompletedAt     time.Time   `json:"completed_at,omitempty"`
	Attempts        int         `json:"attempts,omitempty"`
	Outcome         string      `json:"outcome,omitempty"`
	AppliedRecordID string      `json:"applied_record_id,omitempty"`
}

func classObservationID(caller string, class clientClass) string {
	return hash(caller + "\x00" + string(class))
}

// classSessionToken reports the session token DSH sent in headers. The body
// prompt_cache_key is not read for an unknown caller; the adapters send the
// same value as a session header.
func classSessionToken(headers http.Header) string {
	for _, name := range []string{"Session-Id", "session_id", "X-Session-Affinity", "Thread-Id", "X-Client-Request-Id"} {
		if value := singleHeader(headers, name); value != "" {
			return value
		}
	}
	return ""
}

func validateClassObservation(key string, o classObservation) error {
	if o.Class != classDSH || !validID(o.CallerID) || key != classObservationID(o.CallerID, o.Class) {
		return errors.New("invalid class observation identity")
	}
	if o.StartedAt.IsZero() || o.Attempts < 0 {
		return errors.New("invalid class observation time")
	}
	if o.AppliedRecordID != "" && !validID(o.AppliedRecordID) {
		return errors.New("invalid class observation record")
	}
	if o.SessionID != "" && !isUUID(o.SessionID) {
		return errors.New("invalid class observation session")
	}
	for _, text := range []string{o.KeyLabel, o.UserAgent, o.Originator, o.SessionToken, o.SessionID, o.Provider, o.Model, o.ToFormat, o.Outcome, o.AppliedRecordID} {
		if boundedText(text, 512) != text {
			return errors.New("invalid class observation text")
		}
	}
	return nil
}

// storeClassObservation keeps one row per caller and class. The caller holds
// e.mu; a row that would exceed the record cap evicts the oldest start time.
func (e *engine) storeClassObservation(observation classObservation) {
	key := classObservationID(observation.CallerID, observation.Class)
	if _, exists := e.doc.Classes[key]; !exists && len(e.doc.Classes) >= maxRecords {
		oldestKey := ""
		var oldest time.Time
		for candidate, item := range e.doc.Classes {
			if oldestKey == "" || item.StartedAt.Before(oldest) {
				oldestKey, oldest = candidate, item.StartedAt
			}
		}
		if oldestKey != "" {
			delete(e.doc.Classes, oldestKey)
		}
	}
	e.doc.Classes[key] = observation
	e.generation++
}

func sortedClassObservations(classes map[string]classObservation) []classObservation {
	out := make([]classObservation, 0, len(classes))
	for _, item := range classes {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}
