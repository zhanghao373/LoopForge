package runtime

import (
	"agentflow/internal/codexlogin"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os/exec"
	"time"
)

// Use a fresh tmpfs HOME per invocation. Keep only conversation history and
// platform-managed assets in the durable HOME. Never put auth in the worktree,
// Docker argv, a task payload, or an environment variable.
const stageCodexAuth = `import os,sys
root,old=sys.argv[1:]
os.umask(0o077)
os.mkdir(root,0o700)
for name in ("sessions","archived_sessions","skills"):
    directory=os.path.join(old,name)
    os.makedirs(directory,exist_ok=True)
    os.symlink(directory,os.path.join(root,name))
for name in ("AGENTS.md",):
    source=os.path.join(old,name)
    if os.path.isfile(source):
        os.symlink(source,os.path.join(root,name))
with open(os.path.join(root,"auth.json"),"xb") as f:
    f.write(sys.stdin.buffer.read())
`

func (s *dockerSandbox) stageCodex(ctx context.Context, command *CommandSpec) (func() error, error) {
	if isolatedRuntimeImage(s.dockerfile) == "" || command.Provider != "codex" || command.environment["CODEX_HOME"] == "" {
		return nil, errors.New("ChatGPT 沙箱登录仅支持平台内置的 Docker 隔离沙箱")
	}
	data, err := codexlogin.Snapshot(ctx, command.codexSandboxUser)
	if err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	home := "/dev/shm/loopforge-codex-" + hex.EncodeToString(nonce[:])
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if exec.CommandContext(cleanupCtx, "docker", "exec", s.name, "/bin/rm", "-rf", "--", home).Run() != nil {
			return errors.New("清理 Codex 临时认证失败，请回收工作区")
		}
		return nil
	}
	stageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(stageCtx, "docker", "exec", "-i", s.name, "/usr/bin/python3", "-I", "-c", stageCodexAuth, home, command.environment["CODEX_HOME"])
	cmd.Stdin = bytes.NewReader(data)
	if cmd.Run() != nil {
		return nil, errors.Join(errors.New("无法准备 Codex 沙箱登录"), cleanup())
	}
	*command = WithCommandEnvironment(*command, map[string]string{"CODEX_HOME": home, "CODEX_ACCESS_TOKEN": ""})
	return cleanup, nil
}
