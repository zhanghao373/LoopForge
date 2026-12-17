package codexlogin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fakeAccount = `{"auth_mode":"chatgpt","tokens":{"id_token":"id","access_token":"fake-access","refresh_token":"fake-refresh","account_id":"acct"},"last_refresh":"2099-03-21T00:00:00Z"}`

func fakeCLI(t *testing.T, url string) {
	t.Helper()
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	root := t.TempDir()
	t.Setenv("AGENTFLOW_CODEX_AUTH_DIR", filepath.Join(root, "accounts"))
	bin := filepath.Join(root, "codex")
	t.Setenv("AGENTFLOW_CODEX_BIN", bin)
	script := `#!/bin/sh
set -eu
read init
echo '{"id":1,"result":{}}'
read initialized
read request
case "$request" in
 *account/login/start*)
 echo '{"id":2,"result":{"loginId":"one","type":"chatgptDeviceCode","verificationUrl":"` + url + `","userCode":"TEST-1234"}}'
 echo '` + fakeAccount + `' > "$CODEX_HOME/auth.json"
 echo '{"method":"account/login/completed","params":{"loginId":"one","success":true}}'
 ;;
 *account/read*)
 echo '` + strings.Replace(fakeAccount, "fake-access", "updated", 1) + `' > "$CODEX_HOME/auth.json"
 echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestCodexSandboxLogin(t *testing.T) {
	const url = "https://auth.openai.com/codex/device"
	fakeCLI(t, url)
	var ch Challenge
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Login(ctx, 1, func(c Challenge) { ch = c }, func(commit func() error) error { return commit() }); err != nil {
		t.Fatal(err)
	}
	if ch.Code != "TEST-1234" || ch.URL != url || !Available(1) || Available(2) {
		t.Fatal("wrong login identity or challenge")
	}
	if _, err := Snapshot(ctx, 2); err == nil {
		t.Fatal("cross-user session")
	}
	data, err := Snapshot(ctx, 1)
	if err != nil || strings.Contains(string(data), "fake-refresh") || !strings.Contains(string(data), "fake-access") {
		t.Fatal("invalid sandbox credentials", err)
	}
	if err := os.WriteFile(path(1), []byte(strings.Replace(fakeAccount, "2099", "2001", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	data, err = Snapshot(ctx, 1)
	if err != nil || !strings.Contains(string(data), "updated") || strings.Contains(string(data), "fake-refresh") {
		t.Fatal("refresh failed")
	}
	if Logout(1) != nil || Available(1) {
		t.Fatal("logout failed")
	}
	if err = Login(ctx, 1, func(c Challenge) {}, func(commit func() error) error { cancel(); return commit() }); err == nil || Available(1) {
		t.Fatal("late completion restored login")
	}
}
func TestCodexSandboxRejectUntrustedLink(t *testing.T) {
	fakeCLI(t, "https://auth.openai.com.example.invalid/")
	err := Login(context.Background(), 1, func(Challenge) { t.Fatal("untrusted link") }, func(commit func() error) error { return commit() })
	if !errors.Is(err, ErrLogin) || Available(1) {
		t.Fatal("bad login was accepted")
	}
}
