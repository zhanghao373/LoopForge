package httpapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func TestVerifierVerdictRequiresExplicitBoolean(t *testing.T) {
	user := domain.User{CodexAPIKey: "test-secret-do-not-record"}
	for _, malformed := range []string{
		"passed",
		`{"reason":"only a reason"}`,
		`{"passed":"true","reason":"invalid Boolean"}`,
		`{"passed":true,"reason":""}`,
	} {
		if _, err := decodeVerifierVerdict(malformed, user); err == nil {
			t.Fatalf("accepted %s", malformed)
		}
	}
	result, err := decodeVerifierVerdict(`{"passed":false,"reason":"insufficient evidence","findings":["test-secret-do-not-record"]}`, user)
	if err != nil || result.Passed || len(result.Findings) != 1 || result.Findings[0] == user.CodexAPIKey {
		t.Fatalf("could not decode and redact verdict: %+v, %v", result, err)
	}
}

func TestCursorVerifierUsesSelectedModelAndBlocksTools(t *testing.T) {
	root := t.TempDir()
	req := assistantCLIRequest{
		Executor: "cursor", Model: "cursor:composer-2.5", SessionRoot: root,
		ReviewOnly: true, RemoteBinary: true, SystemPrompt: verifierModelPolicy, Prompt: "example evidence",
	}
	req.Execute = func(_ context.Context, workspace string, cmd runtime.CommandSpec, _ runtime.RunCredentials, sink runtime.EventSink) (string, error) {
		if workspace != filepath.Join(root, "ws") || runtime.CommandEnvironment(cmd)["HOME"] != filepath.Join(root, "home") {
			t.Fatal("Cursor reviewer must use a private workspace and HOME")
		}
		mode, model := slices.Index(cmd.Argv, "--mode"), slices.Index(cmd.Argv, "--model")
		if mode < 0 || cmd.Argv[mode+1] != "ask" || model < 0 || cmd.Argv[model+1] != "composer-2.5" {
			t.Fatalf("unexpected Cursor reviewer mode or model: %v", cmd.Argv)
		}
		if !cmd.AgentCLI.ReviewOnly || slices.Contains(cmd.Argv, "--force") || slices.Contains(cmd.Argv, "--approve-mcps") {
			t.Fatalf("Cursor reviewer has unsafe arguments: %v", cmd.Argv)
		}
		if prompt := cmd.Argv[len(cmd.Argv)-1]; !strings.Contains(prompt, verifierModelPolicy) || !strings.Contains(prompt, "example evidence") {
			t.Fatal("Cursor reviewer must receive the policy and evidence directly")
		}
		if _, err := runtime.InstallConversationApproval(root, "cursor", cmd); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(root, "home", ".cursor")
		hook, err := os.ReadFile(filepath.Join(config, "hooks.json"))
		if err != nil || !strings.Contains(string(hook), "failClosed") || !strings.Contains(string(hook), "deny") {
			t.Fatalf("expected an unconditional deny hook: %s, %v", hook, err)
		}
		data, err := os.ReadFile(filepath.Join(config, "mcp.json"))
		if err != nil || strings.TrimSpace(string(data)) != "{\n  \"mcpServers\": {}\n}" {
			t.Fatalf("expected an empty MCP config: %s, %v", data, err)
		}
		line, _ := json.Marshal(map[string]any{"type": "result", "result": `{"passed":true,"reason":"evidence matched"}`})
		sink(domain.TelemetryEvent{Name: "process.stdout", Message: string(line)})
		return "", nil
	}
	out, _, err := runAssistantCLI(context.Background(), req, domain.User{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := decodeVerifierVerdict(out, domain.User{})
	if err != nil || !verdict.Passed || verdict.Reason != "evidence matched" {
		t.Fatalf("unexpected Cursor verdict: %+v, %v", verdict, err)
	}
}
