import React, { useEffect, useRef, useState } from "react";
import { SelectMenu } from "./ui";
import HarnessIcon from "./HarnessIcon";
import "./sandbox-picker.css";

export function conversationSandboxOptions(sandboxes, project, selected = "", local = false) {
  const available = (sandboxes || []).filter(
    (s) => (s.driver === "docker" || (local && s.driver === "native")) &&
      (s.projectId === project?.id || s.shared),
  );
  const options = [
    { value: "", label: local ? "自动" : "由 Agent 选择" },
    ...available.map((s) => ({ value: s.id, label: s.name || s.id, driver: s.driver })),
  ];
  if (selected && !available.some((s) => s.id === selected)) {
    options.push({
      value: selected,
      label: `环境已不可用 · ${selected}`,
      disabled: true,
    });
  }
  return options;
}

export default function SandboxPicker({ chat, onCreate }) {
  const trigger = useRef(null);
  const [open, setOpen] = useState(false);
  const disabled = !!(
    chat.busy ||
    chat.sandboxBusy ||
    chat.localWorkspaceBusy ||
    chat.session?.shared ||
    chat.readOnly
  );
  useEffect(() => {
    if (disabled) setOpen(false);
  }, [disabled]);
  const projectId = chat.projectId || (chat.localMode && !chat.activeId &&
    chat.projects.find((p) => p.id === "local-sop")?.id);
  if (!projectId) return null;
  if (chat.platformCodex) {
    return <span className="sandbox-context sandbox-fixed" title="ChatGPT 登录使用平台内置隔离沙箱">
      <HarnessIcon name="lock" size={12} interactive={false} />
      <span>Docker 隔离沙箱</span>
    </span>;
  }
  if (chat.sandboxLocked || (chat.localMode && chat.session?.workspaceRunId)) {
    return (
      <span
        className="sandbox-context sandbox-fixed"
        title={chat.sandboxLocked ? "任务会话使用任务的运行环境。" : "当前工作区已绑定环境，换沙箱请新建对话。"}
      >
        <HarnessIcon name="lock" size={12} interactive={false} />
        <span>{chat.workspaceSandbox?.name || chat.sandboxes?.find((s) => s.id === chat.sandboxProfileId)?.name || "任务运行环境"}</span>
      </span>
    );
  }
  const project = chat.projects.find((p) => p.id === projectId);
  const options = conversationSandboxOptions(
    chat.sandboxes,
    project,
    chat.sandboxProfileId,
    chat.localMode,
  );
  const localRunner = chat.localMode && !!(chat.session?.executionTarget?.runnerId || chat.defaultRunnerId);
  const label = localRunner && !chat.sandboxProfileId ? "选择沙箱" :
    options.find((o) => o.value === chat.sandboxProfileId)?.label ||
    options[0].label;
  function describeOption(option) {
    if (!localRunner)
      return option.value ? "" : "按要改的代码自动选择，拿不准时用平台通用 Docker";
    if (!option.value) return "选本机目录时默认使用原生沙箱";
    return option.driver === "docker" ? "Docker 容器 · 可不选代码目录" : "本机原生沙箱";
  }
  const menuOptions = options
    .filter((o) => !o.disabled)
    .map((o) => ({
      id: o.value,
      label: o.label,
      description: describeOption(o),
      icon: o.value ? "terminal" : "folder",
    }));
  return (
    <span className="menu-anchor sandbox-context" title={label}>
      <button
        ref={trigger}
        type="button"
        className="context-pill sandbox-picker"
        aria-label={`运行环境：${label}`}
        aria-haspopup="listbox"
        aria-expanded={open}
        disabled={disabled}
        onClick={() => setOpen(!open)}
      >
        <HarnessIcon name="terminal" size={13} interactive={false} />
        <span>{label}</span>
        <HarnessIcon name="chevron-down" size={12} interactive={false} />
      </button>
      <SelectMenu
        open={open}
        label="沙箱"
        value={chat.sandboxProfileId || ""}
        options={menuOptions}
        onSelect={(id) => void chat.selectSandbox(id)}
        onClose={() => setOpen(false)}
        anchorRef={trigger}
        searchable
        actions={
          onCreate && chat.projectId
            ? [
                {
                  id: "new-sandbox",
                  label: "新增沙箱",
                  icon: "plus",
                  onSelect: onCreate,
                },
              ]
            : []
        }
      />
    </span>
  );
}
