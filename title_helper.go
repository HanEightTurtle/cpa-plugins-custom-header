package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// titleHelperInstruction is the stable prefix DSH uses for its session-title
// helper request. The check parses the body only after this cheap prefilter,
// and only to classify the request: no identity value is derived from prompt
// content.
const titleHelperInstruction = "Create a concise title for an AI coding-assistant session"

// titleHelperPurposeHeader is the hop-local tag DSH's plain-session-id bundle
// adds to every session-title call. It is the authoritative marker: prompt text
// may be reworded by a harness upgrade, and the header is stripped before the
// upstream request.
const titleHelperPurposeHeader = "X-Dsh-Request-Purpose"

// titleHelperPurposeValue is the only purpose value that marks a title helper.
const titleHelperPurposeValue = "session-title"

// titleHelperPurpose reports whether the caller tagged the request as DSH's
// session-title helper through the hop-local purpose header.
func titleHelperPurpose(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(singleHeader(h, titleHelperPurposeHeader)), titleHelperPurposeValue)
}

// titleHelperRequest reports whether the body is DSH's session-title helper:
// its first input item is a developer/system message carrying the title
// instruction. A conversation that merely quotes the sentence later does not
// match, because only the first input item is inspected.
func titleHelperRequest(body []byte) bool {
	if len(body) == 0 || !bytes.Contains(body, []byte(titleHelperInstruction)) {
		return false
	}
	root, err := parseObject(body)
	if err != nil {
		return false
	}
	raw, ok := root.values["input"]
	if !ok {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return false
	}
	first, err := parseObject(items[0])
	if err != nil {
		return false
	}
	role := ""
	if rawRole, ok := first.values["role"]; ok {
		_ = json.Unmarshal(rawRole, &role)
	}
	if role != "developer" && role != "system" {
		return false
	}
	content, ok := first.values["content"]
	if !ok {
		return false
	}
	var text string
	if json.Unmarshal(content, &text) != nil {
		var parts []json.RawMessage
		if json.Unmarshal(content, &parts) != nil || len(parts) == 0 {
			return false
		}
		part, err := parseObject(parts[0])
		if err != nil {
			return false
		}
		if rawText, ok := part.values["text"]; ok {
			_ = json.Unmarshal(rawText, &text)
		}
	}
	return strings.HasPrefix(strings.TrimSpace(text), titleHelperInstruction)
}

// titleMetadataUpdates mirrors the official Codex cloud title request: the body
// carries only a thread_source marker instead of the full turn identity.
func titleMetadataUpdates(m metadataInput) map[string]json.RawMessage {
	if !responsesBody(m.bodyRoot) {
		return nil
	}
	const titleTurn = `{"thread_source":"thread_title"}`
	if m.client != nil {
		raw := m.client.patch(map[string]json.RawMessage{"x-codex-turn-metadata": jsonString(titleTurn)})
		return map[string]json.RawMessage{"client_metadata": raw}
	}
	return map[string]json.RawMessage{
		"client_metadata": []byte(`{"x-codex-turn-metadata":` + string(jsonString(titleTurn)) + `}`),
	}
}
