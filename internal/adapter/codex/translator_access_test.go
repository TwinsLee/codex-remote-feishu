package codex

import (
	"encoding/json"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func TestAccessReviewerFollowsEachPrompt(t *testing.T) {
	for _, source := range []string{"new", "resume", "loaded"} {
		t.Run(source, func(t *testing.T) {
			tr := NewTranslator("inst")
			cmd := agentproto.Command{
				Kind:   agentproto.CommandPromptSend,
				Target: agentproto.Target{CWD: "/project"},
				Prompt: agentproto.Prompt{Inputs: []agentproto.Input{{Type: agentproto.InputText, Text: "test"}}},
			}
			if source != "new" {
				cmd.Target.ThreadID = "t"
			}
			if source == "loaded" {
				if _, err := tr.ObserveClient([]byte(`{"method":"turn/start","params":{"threadId":"t","approvalPolicy":"on-request","approvalsReviewer":"user","sandboxPolicy":{"type":"workspaceWrite"}}}`)); err != nil {
					t.Fatal(err)
				}
			}
			for i, mode := range []string{"auto_review", "confirm", "auto_review", "full_access"} {
				cmd.Overrides.AccessMode = mode
				out, err := tr.TranslateCommand(cmd)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 && source != "loaded" {
					method := "thread/start"
					if source == "resume" {
						method = "thread/resume"
					}
					r := accessFrame(t, out, method)
					params := r["params"].(map[string]any)
					if params["approvalPolicy"] != "on-request" || params["sandbox"] != "workspace-write" || params["approvalsReviewer"] != "auto_review" {
						t.Fatalf("%s: %#v", method, params)
					}
					data, err := json.Marshal(map[string]any{"id": r["id"], "result": map[string]any{"thread": map[string]any{"id": "t"}}})
					if err != nil {
						t.Fatal(err)
					}
					result, err := tr.ObserveServer(data)
					if err != nil {
						t.Fatal(err)
					}
					out = result.OutboundToCodex
					cmd.Target.ThreadID = "t"
				}
				p := accessFrame(t, out, "turn/start")["params"].(map[string]any)
				policy, reviewer, sandbox := "on-request", "auto_review", "workspaceWrite"
				switch mode {
				case "confirm":
					reviewer = "user"
				case "full_access":
					policy, reviewer, sandbox = "never", "", "dangerFullAccess"
				}
				got, _ := p["approvalsReviewer"].(string)
				if got != reviewer || p["approvalPolicy"] != policy || lookupString(p, "sandboxPolicy", "type") != sandbox {
					t.Fatalf("%s: %#v", mode, p)
				}
			}
		})
	}
}

func accessFrame(t *testing.T, frames [][]byte, method string) map[string]any {
	t.Helper()
	var msg map[string]any
	if len(frames) != 1 || json.Unmarshal(frames[0], &msg) != nil || msg["method"] != method {
		t.Fatalf("expected one %s, got %q", method, frames)
	}
	return msg
}

func TestAccessReviewerPreservesExplicitLocalSetting(t *testing.T) {
	tr := NewTranslator("inst")
	r, err := tr.ObserveClient([]byte(`{"method":"turn/start","params":{"threadId":"t","approvalPolicy":"on-request","approvalsReviewer":"auto_review","sandboxPolicy":{"type":"workspaceWrite"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range r.Events {
		if e.Kind == agentproto.EventConfigObserved && e.AccessMode == "auto_review" {
			found = true
		}
	}
	if !found {
		t.Fatal("automatic review observed as manual")
	}
	frames, err := tr.TranslateCommand(agentproto.Command{Kind: agentproto.CommandPromptSend, Target: agentproto.Target{ThreadID: "t"}, Prompt: agentproto.Prompt{Inputs: []agentproto.Input{{Type: agentproto.InputText, Text: "test"}}}})
	if err != nil {
		t.Fatal(err)
	}
	params := accessFrame(t, frames, "turn/start")["params"].(map[string]any)
	if params["approvalsReviewer"] != "auto_review" {
		t.Fatalf("lost local reviewer: %#v", params)
	}
}

func TestAccessReviewerObservedThreadSettings(t *testing.T) {
	tr := NewTranslator("inst")
	for _, r := range []struct{ policy, reviewer, sandbox, mode string }{
		{"on-request", "auto_review", "workspaceWrite", agentproto.AccessModeAutoReview},
		{"on-request", "guardian_subagent", "workspaceWrite", agentproto.AccessModeAutoReview},
		{"on-request", "user", "workspaceWrite", agentproto.AccessModeConfirm},
		{"never", "auto_review", "dangerFullAccess", agentproto.AccessModeFullAccess},
		{"never", "user", "readOnly", ""},
		{"on-request", "", "workspaceWrite", ""},
	} {
		frame, err := json.Marshal(map[string]any{"method": "thread/settings/updated", "params": map[string]any{"threadId": "t", "threadSettings": map[string]any{"approvalPolicy": r.policy, "approvalsReviewer": r.reviewer, "sandboxPolicy": map[string]any{"type": r.sandbox}}}})
		if err != nil {
			t.Fatal(err)
		}
		result, err := tr.ObserveServer(frame)
		if err != nil || len(result.Events) != 1 || result.Events[0].AccessMode != r.mode {
			t.Fatalf("%v emitted %#v: %v", r, result, err)
		}
	}
}

func TestAccessReviewerDoesNotCrossThreadBoundaries(t *testing.T) {
	tr := NewTranslator("inst")
	for _, raw := range []string{
		`{"method":"thread/start","params":{"approvalPolicy":"on-request","approvalsReviewer":"auto_review","config":{"approvals_reviewer":"auto_review"}}}`,
		`{"method":"turn/start","params":{"threadId":"source","approvalPolicy":"on-request","approvalsReviewer":"auto_review","sandboxPolicy":{"type":"workspaceWrite"}}}`,
	} {
		if _, err := tr.ObserveClient([]byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []map[string]any{
		tr.buildThreadStartParamsWithPolicy("/other", agentproto.PromptOverrides{}, nil),
		tr.selectTurnTemplate("other", true),
		tr.selectTurnTemplate("other", false),
	} {
		if p["approvalsReviewer"] != nil || lookupString(p, "config", "approvals_reviewer") != "" {
			t.Errorf("unrelated prompt inherited reviewer: %#v", p)
		}
	}
	if tr.selectTurnTemplate("source", false)["approvalsReviewer"] != "auto_review" {
		t.Fatal("lost source thread reviewer")
	}
}

func TestObservedAccessDoesNotGuessReviewerFromPolicy(t *testing.T) {
	tr := NewTranslator("inst")
	result, err := tr.ObserveClient([]byte(`{"method":"turn/start","params":{"threadId":"t","approvalPolicy":"on-request","sandboxPolicy":{"type":"workspaceWrite"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range result.Events {
		if event.AccessMode != "" {
			t.Fatalf("ambiguous request reported as %q", event.AccessMode)
		}
	}
}
