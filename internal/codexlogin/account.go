// Package codexlogin stores a platform user's Codex login outside all workspaces.
// Only the trusted CLI launched here can refresh an account. Sandboxes receive
// a short-lived copy without the refresh token or any API key.
package codexlogin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

var locks [64]sync.Mutex
var ErrLogin = errors.New("Codex 沙箱登录不可用，请在个人配置中重新授权 ChatGPT")

func Enabled() bool {
	required, _ := strconv.ParseBool(os.Getenv("AGENTFLOW_AUTH_REQUIRED"))
	return required && filepath.IsAbs(os.Getenv("AGENTFLOW_CODEX_AUTH_DIR"))
}
func dir(id int64) string {
	return filepath.Join(os.Getenv("AGENTFLOW_CODEX_AUTH_DIR"), strconv.FormatInt(id, 10))
}
func path(id int64) string { return filepath.Join(dir(id), "auth.json") }
func Available(id int64) bool {
	if id <= 0 || !Enabled() {
		return false
	}
	info, err := os.Lstat(path(id))
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && info.Size() > 0 && info.Size() < 1<<20
}
func Logout(id int64) error {
	if id <= 0 || !Enabled() {
		return ErrLogin
	}
	mu := &locks[id%64]
	mu.Lock()
	defer mu.Unlock()
	if err := os.Remove(path(id)); err != nil && !os.IsNotExist(err) {
		return ErrLogin
	}
	return nil
}

type Challenge struct {
	URL  string `json:"verificationUrl"`
	Code string `json:"userCode"`
}
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result struct {
		Challenge
		LoginID string `json:"loginId"`
		Type    string `json:"type"`
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	} `json:"result"`
	Params struct {
		LoginID string `json:"loginId"`
		Success bool   `json:"success"`
	} `json:"params"`
	Error json.RawMessage `json:"error"`
}

// run uses the CLI's structured device flow; never forward raw CLI output,
// environment credentials, profile data or OAuth errors to the browser.
func run(ctx context.Context, home string, prompt func(Challenge)) error {
	bin := os.Getenv("AGENTFLOW_CODEX_BIN")
	if bin == "" {
		bin = "codex"
	}
	cmd := exec.CommandContext(ctx, bin, "app-server", "--stdio", "-c", `cli_auth_credentials_store="file"`)
	// The npm shim spawns a native child which also owns the stdio pipes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home}
	for _, name := range []string{"PATH", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "CODEX_CA_CERTIFICATE"} {
		if v := os.Getenv(name); v != "" {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ErrLogin
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrLogin
	}
	if err = cmd.Start(); err != nil {
		return ErrLogin
	}
	defer func() { _ = cmd.Cancel(); _ = cmd.Wait() }()
	enc := json.NewEncoder(stdin)
	send := func(id int, method string, params any) error {
		v := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id != 0 {
			v["id"] = id
		}
		return enc.Encode(v)
	}
	if send(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "loopforge", "version": "1"}}) != nil {
		return ErrLogin
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(nil, 1<<20)
	loginID := ""
	for scan.Scan() {
		var m message
		if json.Unmarshal(scan.Bytes(), &m) != nil || len(m.Error) > 0 && string(m.Error) != "null" {
			return ErrLogin
		}
		switch string(m.ID) {
		case "1":
			if send(0, "initialized", map[string]any{}) != nil {
				return ErrLogin
			}
			if prompt == nil {
				if send(2, "account/read", map[string]bool{"refreshToken": true}) != nil {
					return ErrLogin
				}
			} else if send(2, "account/login/start", map[string]string{"type": "chatgptDeviceCode"}) != nil {
				return ErrLogin
			}
		case "2":
			if prompt == nil {
				if m.Result.Account == nil || m.Result.Account.Type != "chatgpt" {
					return ErrLogin
				}
				return nil
			}
			u, err := url.Parse(m.Result.URL)
			if err != nil || u.Scheme != "https" || u.Host != "auth.openai.com" || u.User != nil || m.Result.Type != "chatgptDeviceCode" || m.Result.LoginID == "" || m.Result.Code == "" || len(m.Result.Code) > 64 {
				return ErrLogin
			}
			loginID = m.Result.LoginID
			prompt(m.Result.Challenge)
		default:
			if m.Method == "account/login/completed" && loginID != "" && m.Params.LoginID == loginID {
				if !m.Params.Success {
					return ErrLogin
				}
				return nil
			}
		}
	}
	return ErrLogin
}

type authFile struct {
	Mode   string `json:"auth_mode"`
	Tokens struct {
		ID      string `json:"id_token"`
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Account string `json:"account_id"`
	} `json:"tokens"`
	Updated time.Time `json:"last_refresh"`
}

func read(file string) (authFile, error) {
	var auth authFile
	data, err := os.ReadFile(file)
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &auth) != nil || auth.Mode != "chatgpt" || auth.Tokens.ID == "" || auth.Tokens.Access == "" || auth.Tokens.Refresh == "" || auth.Tokens.Account == "" {
		return authFile{}, ErrLogin
	}
	return auth, nil
}

// Login publishes only a complete login. Cancellation and publication are
// serialized by the caller so a late completion cannot undo logout.
func Login(ctx context.Context, id int64, prompt func(Challenge), publish func(func() error) error) error {
	if id <= 0 || !Enabled() || prompt == nil {
		return ErrLogin
	}
	if os.MkdirAll(dir(id), 0700) != nil {
		return ErrLogin
	}
	temp, err := os.MkdirTemp(dir(id), ".login-")
	if err != nil {
		return ErrLogin
	}
	defer os.RemoveAll(temp)
	if run(ctx, temp, prompt) != nil {
		return ErrLogin
	}
	file := filepath.Join(temp, "auth.json")
	if _, err = read(file); err != nil || os.Chmod(file, 0600) != nil {
		return ErrLogin
	}
	return publish(func() error {
		mu := &locks[id%64]
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil || os.Rename(file, path(id)) != nil {
			return ErrLogin
		}
		return nil
	})
}

// Snapshot refreshes centrally. A sandbox can never write back its auth state.
func Snapshot(ctx context.Context, id int64) ([]byte, error) {
	if id <= 0 || !Enabled() {
		return nil, ErrLogin
	}
	mu := &locks[id%64]
	mu.Lock()
	defer mu.Unlock()
	if !Available(id) {
		return nil, ErrLogin
	}
	auth, err := read(path(id))
	if err != nil {
		return nil, err
	}
	if time.Since(auth.Updated) > time.Hour {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if run(ctx, dir(id), nil) != nil || os.Chmod(path(id), 0600) != nil {
			return nil, ErrLogin
		}
		auth, err = read(path(id))
		if err != nil {
			return nil, err
		}
	}
	auth.Tokens.Refresh = ""
	return json.Marshal(auth)
}
