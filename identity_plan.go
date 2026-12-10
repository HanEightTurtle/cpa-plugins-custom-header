package main

// fieldSource says where one category of the Codex identity comes from. The
// zero value trusts the caller: official clients already send these members.
type fieldSource int

const (
	// sourceInbound keeps the caller's own members; the fill creates none.
	sourceInbound fieldSource = iota
	// sourceDerive synthesizes the members from the request and the applied
	// snapshot. Existing members are never overwritten.
	sourceDerive
	// sourceOmit never emits the members for this class.
	sourceOmit
)

// identityPlan is the explicit per-class table for the identity members that
// after() may synthesize. It replaces the former implicit "family != codex"
// rule: a plan that derives nothing means the caller already speaks Codex.
//
// Categories follow the member groups in codex_synthesis.go:
//   - Identity: installation, session/thread, window and turn ids;
//   - Runtime: agent name, request kind, trigger, sandbox, workspaces and the
//     flavor-specific client fields;
//   - Timing: turn_started_at_unix_ms;
//   - Model: model and reasoning_effort.
type identityPlan struct {
	Identity           fieldSource
	Runtime            fieldSource
	Timing             fieldSource
	Model              fieldSource
	Session            sessionPolicy
	BodyClientMetadata bool
	CompanionHeaders   bool
}

// fills reports whether any member would be synthesized.
func (p identityPlan) fills() bool {
	return p.Identity == sourceDerive || p.Runtime == sourceDerive ||
		p.Timing == sourceDerive || p.Model == sourceDerive
}
