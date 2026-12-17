package runtime

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCodexSandboxBinding(t *testing.T) {
	cred := RunCredentials{CodexSandboxUser: 123456789, Codex: ProviderCredential{APIKey: "must-not-be-used"}}
	cmd := CommandSpec{Argv: []string{"codex", "app-server", "--stdio"}, Provider: "codex", CredentialBindings: []CredentialBinding{BindCodex}}
	if _, err := bindCommand(t.Context(), &capturingSandbox{driver: "local"}, t.TempDir(), cmd, cred); err == nil {
		t.Fatal("accepted non-Docker")
	}
	b, err := bindCommand(t.Context(), &capturingSandbox{driver: "docker"}, t.TempDir(), cmd, cred)
	if err != nil || b.codexSandboxUser != cred.CodexSandboxUser || b.environment["CODEX_API_KEY"] != "" {
		t.Fatal("incorrect sandbox binding", err)
	}
	wire, err := json.Marshal(ConversationCommandFor(cmd, cred))
	if err != nil || strings.Contains(string(wire), "123456789") {
		t.Fatal("sent sandbox login to runner")
	}
}
