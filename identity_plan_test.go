package main

import (
	"strings"
	"testing"
)

func TestIdentityPlanByClass(t *testing.T) {
	for _, tc := range []struct {
		class clientClass
		fill  bool
	}{
		{classCodexTUI, false},
		{classCodexExec, false},
		{classCodexDesktop, false},
		{classCodexVSCode, false},
		{classCodexAtlas, false},
		{classHAPI, false},
		{classClaudeCode, true},
		{classDSH, true},
		{classUnknown, true},
	} {
		plan := tc.class.identityPlan()
		if plan.fills() != tc.fill {
			t.Errorf("%s fills() = %t, want %t", tc.class, plan.fills(), tc.fill)
		}
		if !tc.fill {
			if plan != (identityPlan{}) {
				t.Errorf("%s plan = %+v, want zero", tc.class, plan)
			}
			continue
		}
		if plan.Identity != sourceDerive || plan.Runtime != sourceDerive ||
			plan.Timing != sourceDerive || plan.Model != sourceDerive ||
			plan.Session != derivedSessionPolicy ||
			!plan.BodyClientMetadata || !plan.CompanionHeaders {
			t.Errorf("%s plan = %+v, want full derive", tc.class, plan)
		}
	}
}

func TestIdentityPlanFiltersMemberGroups(t *testing.T) {
	fill := testFill()

	fill.Plan = identityPlan{Identity: sourceDerive}
	names := memberNames(fill.turnMembers())
	want := "installation_id,session_id,thread_id,turn_id,window_id,window_number,context_window_id,root_turn_id"
	if strings.Join(names, ",") != want {
		t.Fatalf("identity-only members = %v", names)
	}
	if fill.headers() != nil {
		t.Fatal("identity-only plan emitted companion headers")
	}
	if fill.clientMembers("{}") != nil {
		t.Fatal("identity-only plan created body client_metadata")
	}

	fill.Plan = identityPlan{}
	if len(fill.turnMembers()) != 0 || fill.headers() != nil || fill.clientMembers("{}") != nil || fill.Plan.fills() {
		t.Fatal("zero plan synthesized members")
	}
}

func TestIdentityPlanFullMemberOrder(t *testing.T) {
	fill := testFill()
	fill.Plan = classDSH.identityPlan()
	names := memberNames(fill.turnMembers())
	want := "installation_id,session_id,thread_id,agent_name,turn_id,window_id,window_number," +
		"context_window_id,request_kind,history_initialization,root_turn_id,thread_source," +
		"turn_trigger,sandbox,sandbox_mode,auto_review_enabled,node_repl_auto_review_required," +
		"node_repl_disabled,workspaces,turn_started_at_unix_ms,analytics_enabled,model," +
		"reasoning_effort,workspace_kind"
	if strings.Join(names, ",") != want {
		t.Fatalf("full member order changed:\n got %v\nwant %s", names, want)
	}
}

func memberNames(members []fillMember) []string {
	names := make([]string, 0, len(members))
	for _, member := range members {
		names = append(names, member.Name)
	}
	return names
}
