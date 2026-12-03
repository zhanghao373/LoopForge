import React, { useCallback, useEffect, useState } from "react";
import { api } from "./api";
import HarnessIcon from "./HarnessIcon";
import { IconButton } from "./ui";
import "./local-source-picker.css";

function baseName(raw) {
  if (!raw) return "";
  const parts = String(raw).replace(/\/+$/, "").split("/").filter(Boolean);
  return parts[parts.length - 1] || raw;
}

export default function LocalSourcePicker({
  chat,
  boundPath = "",
  onOpenChanges,
}) {
  const [open, setOpen] = useState(false);
  const [browsePath, setBrowsePath] = useState("");
  const [inputPath, setInputPath] = useState("");
  const [listing, setListing] = useState({
    path: "",
    parent: "",
    selectable: false,
    directories: [],
  });
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  const runnerId =
    chat.session?.executionTarget?.runnerId ||
    chat.defaultRunnerId ||
    chat.machines?.find((m) => m.status === "online")?.id ||
    chat.machines?.[0]?.id ||
    "";

  const loadDirectory = useCallback(
    async (targetPath) => {
      if (!runnerId) {
        setError("请先连接并选择一台在线的本机执行机器");
        return;
      }
      setLoading(true);
      setError("");
      try {
        const qs = new URLSearchParams({ path: targetPath || "" });
        const res = await api(
          `/api/sop-launch/runners/${encodeURIComponent(runnerId)}/directories?${qs}`,
        );
        setListing({
          path: res?.path || "",
          parent: res?.parent || "",
          selectable: !!res?.selectable,
          directories: Array.isArray(res?.directories) ? res.directories : [],
        });
        const resolved = res?.path || targetPath || "";
        setBrowsePath(resolved);
        setInputPath(resolved);
      } catch (e) {
        setError(e.message || "无法读取本机目录");
      } finally {
        setLoading(false);
      }
    },
    [runnerId],
  );

  useEffect(() => {
    if (!open) return;
    const initial = chat.localSourcePath || "";
    void loadDirectory(initial);
  }, [open, chat.localSourcePath, loadDirectory]);

  useEffect(() => {
    if (!open) return undefined;
    const onKey = (e) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        setOpen(false);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open]);

  if (!chat.localMode) return null;

  const lockedWorkspace = !!(chat.session?.workspaceRunId || chat.session?.runId);
  const effectiveBound = boundPath || (lockedWorkspace ? chat.localSourcePath : "");

  if (lockedWorkspace) {
    if (!effectiveBound) return null;
    return (
      <button
        type="button"
        className="local-source-fixed"
        title={`当前隔离 Git Worktree 源自：${effectiveBound}（点击查看实时改动或写回本地分支）`}
        onClick={onOpenChanges}
      >
        <HarnessIcon name="git" size={13} interactive={false} />
        <span>{baseName(effectiveBound)}</span>
        <span className="local-source-tag">Worktree</span>
      </button>
    );
  }

  const activePath = chat.localSourcePath || "";
  const disabled = !!(chat.busy || chat.localWorkspaceBusy || chat.readOnly);

  async function confirmSelection() {
    const chosen = (inputPath || listing.path || browsePath || "").trim();
    if (!chosen) return;
    const ok = await chat.setLocalSourcePath(chosen);
    if (ok !== false) setOpen(false);
  }

  return (
    <>
      <span className="local-source-wrap">
        <button
          type="button"
          className={`context-pill local-source-picker${activePath ? " is-selected" : " is-unset"}`}
          title={
            activePath
              ? `已选本机目录：${activePath}（发消息时自动创建独立 Git Worktree 隔离副本）`
              : "选择本机代码目录，对话将在独立 Git Worktree 副本中开启全量原生工具"
          }
          aria-label={activePath ? `代码目录：${baseName(activePath)}` : "选择本机目录"}
          disabled={disabled}
          onClick={() => setOpen(true)}
        >
          <HarnessIcon name={activePath ? "git" : "folder"} size={13} interactive={false} />
          <span>{activePath ? baseName(activePath) : "选择本机目录"}</span>
          {activePath ? <span className="local-source-tag">Worktree 隔离</span> : null}
          <HarnessIcon name="chevron-down" size={11} interactive={false} />
        </button>
        {activePath ? (
          <button
            type="button"
            className="local-source-clear"
            title="取消绑定本机目录（恢复纯对话模式）"
            aria-label="取消本机目录"
            disabled={disabled}
            onClick={() => void chat.setLocalSourcePath("")}
          >
            <HarnessIcon name="close" size={12} interactive={false} />
          </button>
        ) : null}
      </span>

      {open ? (
        <div
          className="local-source-modal-backdrop"
          onClick={(e) => {
            if (e.target === e.currentTarget) setOpen(false);
          }}
        >
          <div
            className="local-source-modal"
            role="dialog"
            aria-modal="true"
            aria-label="选择本机代码目录"
          >
            <div className="local-source-modal-head">
              <div>
                <h3>选择本机代码目录</h3>
                <p>
                  每个对话自动基于所选目录生成独立 Git Worktree 隔离工作区，原生启用读写/终端/项目规则，完成后可一键写回本地分支。
                </p>
              </div>
              <IconButton label="关闭" onClick={() => setOpen(false)}>
                <HarnessIcon name="close" size={15} />
              </IconButton>
            </div>

            <div className="local-source-path-bar">
              <button
                type="button"
                className="local-source-nav-btn"
                disabled={loading || (!listing.parent && !browsePath)}
                onClick={() => void loadDirectory(listing.parent || "")}
              >
                <HarnessIcon name="chevron-left" size={13} />
                上级
              </button>
              <input
                type="text"
                value={inputPath}
                placeholder="/Users/... 输入或浏览本机项目目录"
                aria-label="本机项目绝对路径"
                onChange={(e) => setInputPath(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    void loadDirectory(inputPath.trim());
                  }
                }}
              />
              <button
                type="button"
                className="local-source-nav-btn"
                disabled={loading}
                onClick={() => void loadDirectory(inputPath.trim())}
              >
                浏览
              </button>
            </div>

            <div className="local-source-dir-list" role="listbox" aria-label="子目录列表">
              {loading ? (
                <p className="local-source-empty">正在读取执行机目录…</p>
              ) : error ? (
                <p className="local-source-error" role="alert">{error}</p>
              ) : listing.directories.length ? (
                listing.directories.map((dir) => (
                  <button
                    key={dir}
                    type="button"
                    className="local-source-dir-row"
                    onClick={() => void loadDirectory(dir)}
                  >
                    <span className="local-source-dir-name">
                      <HarnessIcon name="folder" size={14} interactive={false} />
                      <span>{ listing.path ? baseName(dir) : dir }</span>
                    </span>
                    <HarnessIcon name="chevron-right" size={13} interactive={false} />
                  </button>
                ))
              ) : (
                <p className="local-source-empty">
                  当前目录下没有更多子文件夹，可直接选择当前目录。
                </p>
              )}
            </div>

            <div className="local-source-modal-foot">
              <button
                type="button"
                className="local-source-nav-btn"
                onClick={() => setOpen(false)}
              >
                取消
              </button>
              <button
                type="button"
                className="local-source-confirm-btn"
                disabled={loading || !(inputPath.trim() || (listing.selectable && listing.path))}
                onClick={() => void confirmSelection()}
              >
                <HarnessIcon name="check" size={14} interactive={false} />
                使用此目录（独立 Worktree）
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </>
  );
}
