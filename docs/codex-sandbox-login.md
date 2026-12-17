# Codex 沙箱登录

平台支持用户通过 ChatGPT 设备码登录。每个 LoopForge 用户单独授权，无需接入个人 Runner 或挂载电脑上的 ~/.codex。只在信任平台管理员和沙箱内代码时使用。沙箱里的进程可能读取本次执行的访问令牌。

## 启用

平台使用包含 Codex CLI 的镜像，启用账号认证并配置独立的私有可写目录。Docker Compose 可通过环境变量 AGENTFLOW_CODEX_AUTH_DIR=/data/codex-accounts 开启。Kubernetes 在平台容器上配置以下字段。

```yaml
env:
  - name: AGENTFLOW_AUTH_REQUIRED
    value: "true"
  - name: AGENTFLOW_CODEX_AUTH_DIR
    value: /var/lib/loopforge/codex-accounts
  - name: AGENTFLOW_ISOLATED_IMAGE
    value: "registry.example.com/loopforge:your-version"
volumeMounts:
  - name: codex-accounts
    mountPath: /var/lib/loopforge/codex-accounts
```

在 Pod 的 spec.volumes 中引用已创建的专用 PVC。

```yaml
volumes:
  - name: codex-accounts
    persistentVolumeClaim:
      claimName: loopforge-codex-accounts
```

- 当前版本使用一个同时处理 HTTP 和执行请求的平台实例。登录流程和刷新锁保存在进程内。私有卷只挂平台，限制访问并加密存储。不要挂到工作区、代码目录、静态文件目录或执行沙箱。更换用户数据库时同时隔离认证卷。
- 需要已有的 Docker 执行环境、内置 generic-docker 沙箱和可信隔离镜像，镜像须有 Codex CLI 和 Python 3。Docker 主机需要能挂载平台的工作区、对话和 CLI 目录。仅挂 PVC 无法提供 Docker 执行能力。未实现 Kubernetes 原生 Pod 沙箱，也不向远端 Runner 或云端机器池分发订阅凭据。
- 平台及沙箱需要能访问 OpenAI。使用 HTTPS 并让反向代理保留原始 Host。未启用平台认证或未配置绝对路径时入口关闭。

## 使用和验证

1. 在「设置 → 个人配置 → 个人凭证」的「Codex 沙箱登录」中选择「登录 ChatGPT」。在 OpenAI 授权页输入设备码，按提示启用设备码登录。不要分享设备码。
2. 显示已连接后新建 Codex 对话，选择「平台沙箱 · ChatGPT」和可写项目。已有对话保留原执行目标。仅含 Codex 和脚本节点、使用内置 Docker 隔离沙箱的 SOP 可选择「平台 Docker 沙箱」。需要代码时使用可访问的 Git 仓库。
3. 用同一用户刷新页面，检查连接状态和新对话工作区。其他用户需单独授权。授权失效时退出后重新登录。退出会删除平台保存的登录文件，不能撤回已交给运行中任务的访问令牌。需要立即停止使用时先停止任务并回收工作区。
