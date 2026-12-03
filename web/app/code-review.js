// ================= 交互式 PR 代码评审与多轮修订工作台 =================
const codeReviewState = {
  open: false,
  runId: '',
  nodeId: '',
  overview: null,
  diffText: '',
  diffTruncated: false,
  diffMode: 'full', // full | since_initial | round
  diffRound: 0,
  filter: 'all', // all | open | confirmed_fix | fixed | wont_fix
  activeFile: '',
  composer: null, // { path, startLine, endLine, side, snippet } | { global: true }
  composerDraft: '',
  replyDrafts: new Map(),
  reviewerModel: localStorage.getItem('agentflow.crv.reviewerModel') || '',
  reviewerEffort: localStorage.getItem('agentflow.crv.reviewerEffort') || '',
  crossReviewModel: localStorage.getItem('agentflow.crv.crossReviewModel') || '',
  crossReviewFocus: '',
  coderModel: localStorage.getItem('agentflow.crv.coderModel') || '',
  coderEffort: localStorage.getItem('agentflow.crv.coderEffort') || '',
  globalInstruction: '',
  autoVerifyFix: true,
  busy: false,
  pollTimer: null,
};

function parseCodeReviewUnifiedDiff(text = '') {
  const hunkRe = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@ ?(.*)$/;
  const files = [];
  let file = null;
  let hunk = null;
  let oldNo = 0;
  let newNo = 0;
  const flush = () => {
    if (file) files.push(file);
    file = null;
    hunk = null;
  };
  for (const line of String(text || '').replace(/\r\n/g, '\n').split('\n')) {
    if (line.startsWith('diff --git ')) {
      flush();
      const m = /^diff --git a\/(.+?) b\/(.+)$/.exec(line);
      const path = m ? m[2] : '';
      const slash = path.startsWith('sources/') ? path.split('/').slice(0, 2).join('/') : '';
      file = {
        path,
        oldPath: m ? m[1] : '',
        repository: slash || '工作区',
        status: 'M',
        binary: false,
        hunks: [],
        additions: 0,
        deletions: 0,
      };
      continue;
    }
    if (!file) continue;
    if (!line) continue;
    if (line.startsWith('new file mode')) { file.status = 'A'; continue; }
    if (line.startsWith('deleted file mode')) { file.status = 'D'; continue; }
    if (line.startsWith('rename from ')) { file.oldPath = line.slice(12).trim(); file.status = 'R'; continue; }
    if (line.startsWith('rename to ')) { file.path = line.slice(10).trim(); file.status = 'R'; continue; }
    if (line.startsWith('Binary files ') || line.startsWith('GIT binary patch')) {
      file.binary = true;
      hunk = null;
      continue;
    }
    if (line.startsWith('--- ') || line.startsWith('+++ ') || line.startsWith('index ') ||
        line.startsWith('similarity index') || line.startsWith('old mode') || line.startsWith('new mode')) {
      continue;
    }
    const header = hunkRe.exec(line);
    if (header) {
      hunk = { header: line, section: (header[3] || '').trim(), lines: [] };
      file.hunks.push(hunk);
      oldNo = Number(header[1]);
      newNo = Number(header[2]);
      continue;
    }
    if (!hunk || line.startsWith('\\')) continue;
    const mark = line[0];
    const body = line.slice(1);
    if (mark === '+') {
      hunk.lines.push({ kind: 'add', text: body, oldNo: 0, newNo });
      newNo += 1;
      file.additions += 1;
    } else if (mark === '-') {
      hunk.lines.push({ kind: 'del', text: body, oldNo, newNo: 0 });
      oldNo += 1;
      file.deletions += 1;
    } else if (mark === ' ') {
      hunk.lines.push({ kind: 'ctx', text: body, oldNo, newNo });
      oldNo += 1;
      newNo += 1;
    } else {
      hunk = null;
    }
  }
  flush();
  return files;
}

function crvEngineOfModel(val = '') {
  const s = String(val || '').trim();
  return s.includes(':') ? s.split(':')[0].toLowerCase() : s.toLowerCase();
}

function crvSuggestHeterogeneousModel(excludeEngines = []) {
  const ready = Array.isArray(codeReviewState.overview?.readyClis) ? codeReviewState.overview.readyClis : [];
  const excluded = new Set(excludeEngines.filter(Boolean).map(x => String(x).toLowerCase()));
  const candidates = ready.length ? ready : ['cursor', 'agy', 'codex', 'claude-code'];
  const picked = candidates.find(id => !excluded.has(String(id).toLowerCase())) || candidates[0] || 'cursor';
  return `${picked}:default`;
}

function crvEffortSelectHTML(attr, selectedValue) {
  const levels = [
    ['', '默认强度'],
    ['low', '低 low'],
    ['medium', '中 medium'],
    ['high', '高 high'],
    ['xhigh', '超高 xhigh'],
  ];
  return `<select class="crv-backend-select" ${attr}>${levels.map(([v, label]) => `<option value="${v}"${v === (selectedValue || '') ? ' selected' : ''}>${label}</option>`).join('')}</select>`;
}

function crvModelChoices(defaultEngine = '') {
  const cat = window.AgentFlowAssistantModels?.catalog?.() || {};
  const models = Array.isArray(cat.models) ? cat.models : [];
  const engines = Array.isArray(cat.engines) ? cat.engines : [];
  const executors = Array.isArray(typeof state !== 'undefined' ? state.data?.executors : null) ? state.data.executors : [];
  const readySet = new Set((codeReviewState.overview?.readyClis || []).map(x => String(x).toLowerCase()));
  const rawGroups = new Map();
  const addOption = (engId, baseName, id, label) => {
    if (!id) return;
    const key = String(engId || baseName).toLowerCase();
    if (!rawGroups.has(key)) {
      const tag = readySet.size ? (readySet.has(key) ? ' · 本机就绪' : ' · 未检测到本机 CLI') : '';
      rawGroups.set(key, { ready: !readySet.size || readySet.has(key), label: `${baseName}${tag}`, items: [] });
    }
    const list = rawGroups.get(key).items;
    if (!list.some(item => item.id === id)) list.push({ id, label });
  };
  for (const eng of engines) {
    if (!eng?.id) continue;
    addOption(eng.id, eng.name || eng.id, `${eng.id}:default`, `${eng.name || eng.id} · 默认模型`);
  }
  for (const ex of executors) {
    if (!ex?.id || ex.id === 'a2a' || ex.id === 'mock') continue;
    const normId = ex.id === 'claude' ? 'claude-code' : ex.id;
    addOption(normId, ex.name || normId, `${normId}:default`, `${ex.name || normId} · 默认模型`);
  }
  for (const m of models) {
    if (!m?.id || m.id === 'default') continue;
    const engId = m.engine || (m.id.includes(':') ? m.id.split(':')[0] : 'codebuddy');
    const engObj = engines.find(e => e.id === engId) || executors.find(e => e.id === engId);
    const groupName = engObj?.name || engId;
    const fullId = m.id.includes(':') ? m.id : `${engId}:${m.id}`;
    addOption(engId, groupName, fullId, `${groupName} · ${m.name || m.id}`);
  }
  if (!rawGroups.size) {
    addOption('codex', 'Codex', 'codex:default', 'Codex · 默认模型');
    addOption('cursor', 'Cursor', 'cursor:default', 'Cursor · 默认模型');
    addOption('agy', 'Antigravity', 'agy:default', 'Antigravity · 默认模型');
    addOption('claude-code', 'Claude Code', 'claude-code:default', 'Claude Code · 默认模型');
  }
  const sorted = Array.from(rawGroups.values()).sort((a, b) => Number(b.ready) - Number(a.ready));
  const groups = new Map(sorted.map(g => [g.label, g.items]));
  const fallback = defaultEngine ? `${defaultEngine}:default` : '';
  return { groups, fallback };
}

function crvModelSelectHTML(attr, selectedValue, defaultEngine) {
  const { groups, fallback } = crvModelChoices(defaultEngine);
  const chosen = selectedValue || fallback;
  const html = [];
  for (const [groupLabel, items] of groups.entries()) {
    const opts = items.map(item => `<option value="${escapeHTML(item.id)}"${item.id === chosen ? ' selected' : ''}>${escapeHTML(item.label)}</option>`).join('');
    html.push(`<optgroup label="${escapeHTML(groupLabel)}">${opts}</optgroup>`);
  }
  return `<select class="crv-backend-select" ${attr}>${html.join('')}</select>`;
}

function crvThreadMatchesFilter(th, filter) {
  switch (filter) {
    case 'open': return th.status === 'open';
    case 'confirmed_fix': return th.status === 'confirmed_fix' || th.status === 'fixing';
    case 'fixed': return th.status === 'fixed_pending_check' || th.status === 'resolved';
    case 'wont_fix': return th.status === 'wont_fix';
    default: return true;
  }
}

function crvSeverityBadgeHTML(sev) {
  const map = {
    blocker: ['error', '阻断'],
    major: ['warn', '重要'],
    nit: ['neutral', '建议'],
    question: ['info', '疑问'],
  };
  const [tone, label] = map[sev] || ['neutral', sev || '评审'];
  return `<span class="hui-badge" data-size="sm" data-tone="${tone}"><span class="hui-badge-label">${escapeHTML(label)}</span></span>`;
}

function crvStatusBadgeHTML(status) {
  const map = {
    open: ['warn', '待讨论'],
    confirmed_fix: ['accent', '已确认待改'],
    fixing: ['info', '正在修改…'],
    fixed_pending_check: ['success', '已修改待确认'],
    resolved: ['success', '已解决'],
    wont_fix: ['neutral', '决定不改'],
  };
  const [tone, label] = map[status] || ['neutral', status || '待处理'];
  return `<span class="hui-badge" data-size="sm" data-tone="${tone}"><span class="hui-badge-label">${escapeHTML(label)}</span></span>`;
}

function crvNormalizeThreadPath(th) {
  const p = String(th.path || '').replace(/^\/+/, '');
  const repo = String(th.repository || '').trim();
  if (repo && repo !== 'workspace' && p && !p.startsWith(repo + '/')) {
    return `${repo}/${p}`;
  }
  return p;
}

function ensureCodeReviewModalHost() {
  let modal = document.getElementById('codeReviewModal');
  if (!modal) {
    modal = document.createElement('div');
    modal.id = 'codeReviewModal';
    modal.hidden = true;
    modal.setAttribute('role', 'dialog');
    modal.setAttribute('aria-modal', 'true');
    modal.setAttribute('aria-label', '代码评审与修订工作台');
    document.body.appendChild(modal);
    document.addEventListener('keydown', e => {
      if (e.key === 'Escape' && codeReviewState.open) {
        if (codeReviewState.composer) {
          codeReviewState.composer = null;
          paintCodeReviewWorkbench();
          return;
        }
        closeCodeReviewWorkbench();
      }
    });
  }
  return modal;
}

function closeCodeReviewWorkbench() {
  codeReviewState.open = false;
  if (codeReviewState.pollTimer) {
    clearInterval(codeReviewState.pollTimer);
    codeReviewState.pollTimer = null;
  }
  const modal = document.getElementById('codeReviewModal');
  if (modal) modal.hidden = true;
}

async function openCodeReviewWorkbench(runId, nodeId) {
  if (!runId || !nodeId) return;
  ensureCodeReviewModalHost();
  if (codeReviewState.runId !== runId || codeReviewState.nodeId !== nodeId) {
    codeReviewState.replyDrafts.clear();
    codeReviewState.composerDraft = '';
    codeReviewState.globalInstruction = '';
  }
  codeReviewState.open = true;
  codeReviewState.runId = runId;
  codeReviewState.nodeId = nodeId;
  codeReviewState.diffMode = 'full';
  codeReviewState.diffRound = 0;
  codeReviewState.composer = null;
  const modal = document.getElementById('codeReviewModal');
  modal.hidden = false;
  modal.innerHTML = `<div class="crv-shell"><div class="crv-empty" style="margin:auto;border:0">正在加载 PR 代码评审工作台…</div></div>`;
  try {
    await window.AgentFlowAssistantModels?.load?.();
  } catch {}
  await refreshCodeReviewData(true);
  syncCodeReviewPolling();
}

function syncCodeReviewPolling() {
  if (codeReviewState.pollTimer) {
    clearInterval(codeReviewState.pollTimer);
    codeReviewState.pollTimer = null;
  }
  if (!codeReviewState.open) return;
  const fixing = codeReviewState.overview?.session?.phase === 'fixing' ||
    (codeReviewState.overview?.rounds || []).some(r => r.status === 'running');
  const arguing = (codeReviewState.overview?.threads || []).some(t => t.arguing);
  const crossReviewing = !!codeReviewState.overview?.session?.crossReviewing;
  if (fixing || arguing || crossReviewing) {
    codeReviewState.pollTimer = setInterval(async () => {
      if (!codeReviewState.open || document.hidden) return;
      const wasFixing = codeReviewState.overview?.session?.phase === 'fixing' ||
        (codeReviewState.overview?.rounds || []).some(r => r.status === 'running');
      const wasArguing = (codeReviewState.overview?.threads || []).some(t => t.arguing);
      const wasCross = !!codeReviewState.overview?.session?.crossReviewing;
      await refreshCodeReviewData(false);
      const stillFixing = codeReviewState.overview?.session?.phase === 'fixing' ||
        (codeReviewState.overview?.rounds || []).some(r => r.status === 'running');
      const stillArguing = (codeReviewState.overview?.threads || []).some(t => t.arguing);
      const stillCross = !!codeReviewState.overview?.session?.crossReviewing;
      if (wasFixing && !stillFixing) {
        const rounds = codeReviewState.overview?.rounds || [];
        const latest = rounds[rounds.length - 1];
        if (latest?.status === 'succeeded') {
          codeReviewState.diffMode = 'round';
          codeReviewState.diffRound = latest.number;
          await loadCodeReviewDiff();
          toast(`第 ${latest.number} 轮代码修改已完成，已切换至本轮增量 Diff`, 'ok');
        } else if (latest?.status === 'failed') {
          toast(`第 ${latest.number} 轮修改失败：${latest.error || '请查看记录'}`, 'err');
        }
        syncCodeReviewPolling();
        paintCodeReviewWorkbench();
      } else if ((wasArguing && !stillArguing) || (wasCross && !stillCross)) {
        if (wasCross && !stillCross) {
          const passes = codeReviewState.overview?.session?.passes || [];
          const lastPass = passes[passes.length - 1];
          if (lastPass?.origin === 'cross_review') {
            toast(`${lastPass.engine} 交叉审查完成（新增 ${lastPass.findings || 0} 条发现）`, 'ok');
          }
        }
        syncCodeReviewPolling();
        paintCodeReviewWorkbench();
      }
    }, 1800);
  }
}

async function refreshCodeReviewData(loadDiffToo = true) {
  const { runId, nodeId } = codeReviewState;
  if (!runId || !nodeId) return;
  try {
    const overview = await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review`, { silent: true });
    codeReviewState.overview = overview;
    if (overview?.session && typeof overview.session.autoVerifyFix === 'boolean') {
      codeReviewState.autoVerifyFix = overview.session.autoVerifyFix;
    }
    if (!codeReviewState.reviewerModel && overview?.defaultReviewer) {
      codeReviewState.reviewerModel = `${overview.defaultReviewer}:default`;
    }
    if (!codeReviewState.coderModel && overview?.defaultCoder) {
      codeReviewState.coderModel = `${overview.defaultCoder}:default`;
    }
    if (!codeReviewState.crossReviewModel) {
      const used = [overview?.upstreamCoder, overview?.defaultReviewer, ...(overview?.session?.passes || []).map(p => p.engine)];
      codeReviewState.crossReviewModel = crvSuggestHeterogeneousModel(used);
    }
    if (loadDiffToo) {
      await loadCodeReviewDiff();
    }
    paintCodeReviewWorkbench();
  } catch (e) {
    toast(e.message || '加载代码评审失败', 'err');
  }
}

async function loadCodeReviewDiff() {
  const { runId, nodeId, diffMode, diffRound } = codeReviewState;
  const params = new URLSearchParams({ mode: diffMode || 'full' });
  if (diffMode === 'round' && diffRound > 0) params.set('round', String(diffRound));
  try {
    const res = await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/diff?${params}`, { silent: true });
    codeReviewState.diffText = res?.diff || '';
    codeReviewState.diffTruncated = !!res?.truncated;
  } catch (e) {
    codeReviewState.diffText = '';
    toast(e.message || '读取代码差异失败', 'err');
  }
}

function crvThreadCardHTML(th) {
  const commentsHTML = (th.comments || []).map(c => {
    const isHuman = c.authorKind === 'human';
    const who = c.authorName || (isHuman ? '审核人' : `${c.engine || 'AI'} Reviewer`);
    const engineTag = !isHuman && (c.engine || c.model) ? ` · <code>${escapeHTML([c.engine, c.model].filter(Boolean).join(':'))}</code>` : '';
    const time = c.createdAt ? new Date(c.createdAt).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' }) : '';
    return `<div class="crv-comment${isHuman ? ' is-human' : ''}">
      <div class="crv-comment-head"><span><b>${escapeHTML(who)}</b>${engineTag}</span><span>${escapeHTML(time)}</span></div>
      <div class="crv-comment-body">${escapeHTML(c.body || '')}</div>
    </div>`;
  }).join('');

  const showFixSpec = th.status === 'confirmed_fix' || th.status === 'open';
  const fixSpecHTML = showFixSpec ? `<div class="crv-fix-spec-box">
    <label>修改结论</label>
    <input type="text" data-thread-fix-spec="${escapeHTML(th.id)}" value="${escapeHTML(th.agreedFix || '')}" placeholder="收敛后要让 Coder 怎么改（确认待改时自动携带）">
  </div>` : th.status === 'wont_fix' ? `<div class="crv-fix-spec-box">
    <label>不改原因</label>
    <input type="text" data-thread-wontfix="${escapeHTML(th.id)}" value="${escapeHTML(th.wontFixReason || '')}" placeholder="说明为什么不改，避免下游联调重复报错">
  </div>` : '';

  const roundTag = th.lastFixedRound ? `<span class="hui-badge" data-size="sm" data-tone="info"><span class="hui-badge-label">Round #${th.lastFixedRound}</span></span>` : '';
  const originTag = th.origin === 'cross_review' ? `<span class="hui-badge" data-size="sm" data-tone="accent"><span class="hui-badge-label">交叉复审</span></span>` : '';
  const arguingTag = th.arguing ? `<span class="hui-badge" data-size="sm" data-tone="info"><span class="hui-lamp"></span><span class="hui-badge-label">AI 核实回复中…</span></span>` : '';
  const locTag = th.path ? `<code class="crv-sub">${escapeHTML(th.path)}${th.startLine ? `#L${th.startLine}` : ''}</code>` : '<span class="crv-sub">全局意见</span>';
  const replyDraft = codeReviewState.replyDrafts.get(th.id) || '';
  const firstAuthorEngine = (th.comments || []).find(c => c.engine)?.engine || '';
  const secondOpinionModel = crvSuggestHeterogeneousModel([firstAuthorEngine]);
  const secondOpinionEngine = crvEngineOfModel(secondOpinionModel);

  return `<article class="crv-thread" data-thread-id="${escapeHTML(th.id)}">
    <div class="crv-thread-head">
      <div class="crv-thread-meta">
        ${crvSeverityBadgeHTML(th.severity)}
        ${crvStatusBadgeHTML(th.status)}
        ${originTag}
        ${roundTag}
        ${arguingTag}
        <span class="crv-thread-title">${escapeHTML(th.title || '评审意见')}</span>
        ${locTag}
      </div>
      <div class="crv-inline-controls">
        <button type="button" class="button ${th.status === 'confirmed_fix' ? 'primary' : 'ghost'} small" data-thread-status="${escapeHTML(th.id)}" data-status="confirmed_fix">确认待改</button>
        <button type="button" class="button ${th.status === 'wont_fix' ? 'primary' : 'ghost'} small" data-thread-status="${escapeHTML(th.id)}" data-status="wont_fix">决定不改</button>
        <button type="button" class="button ${th.status === 'resolved' ? 'primary' : 'ghost'} small" data-thread-status="${escapeHTML(th.id)}" data-status="resolved">已解决</button>
      </div>
    </div>
    <div class="crv-comments">${commentsHTML}</div>
    ${fixSpecHTML}
    <div class="crv-reply-box">
      <textarea rows="2" data-thread-reply="${escapeHTML(th.id)}" placeholder="反驳 AI 的判断、补充业务上下文，或继续追问（支持切换右侧 Reviewer Backend 听取不同模型意见）…">${escapeHTML(replyDraft)}</textarea>
      <div class="crv-reply-actions">
        <div class="crv-inline-controls">
          <span class="crv-sub">Reviewer:</span>
          ${crvModelSelectHTML(`data-thread-reviewer="${escapeHTML(th.id)}"`, codeReviewState.reviewerModel, codeReviewState.overview?.defaultReviewer)}
          ${crvEffortSelectHTML(`data-thread-effort="${escapeHTML(th.id)}"`, codeReviewState.reviewerEffort)}
        </div>
        <div class="crv-inline-controls">
          ${secondOpinionEngine && secondOpinionEngine !== firstAuthorEngine ? `<button type="button" class="button ghost small" data-second-opinion="${escapeHTML(th.id)}" data-second-model="${escapeHTML(secondOpinionModel)}" ${th.arguing ? 'disabled' : ''} title="使用异构 CLI (${escapeHTML(secondOpinionEngine)}) 独立复核此问题是否成立">换 ${escapeHTML(secondOpinionEngine)} 第二意见</button>` : ''}
          <button type="button" class="button ghost small" data-send-argue="${escapeHTML(th.id)}" ${th.arguing ? 'disabled' : ''}>${th.arguing ? 'AI 核实回复中…' : '跟 AI Reviewer 辩论 / 核实'}</button>
        </div>
      </div>
    </div>
  </article>`;
}

function crvInlineComposerHTML(comp) {
  const where = comp.global ? '新建全局评审意见' : `${comp.path}${comp.startLine ? ` · 第 ${comp.startLine} 行` : ' · 文件级评论'}`;
  return `<div class="crv-thread-slot crv-composer">
    <div class="crv-thread">
      <div class="crv-thread-head">
        <span class="crv-thread-title">${escapeHTML(where)}</span>
        <button type="button" class="button ghost small" data-cancel-composer>取消</button>
      </div>
      <textarea rows="3" id="crvNewCommentBody" placeholder="输入具体修改要求（直接加入待改清单），或提出疑问跟 AI Reviewer 讨论…">${escapeHTML(codeReviewState.composerDraft || '')}</textarea>
      <div class="crv-reply-actions">
        <div class="crv-inline-controls">
          <span class="crv-sub">讨论用 Reviewer:</span>
          ${crvModelSelectHTML('id="crvNewCommentReviewer"', codeReviewState.reviewerModel, codeReviewState.overview?.defaultReviewer)}
        </div>
        <div class="crv-inline-controls">
          <button type="button" class="button ghost small" data-submit-composer="argue">先跟 AI 讨论</button>
          <button type="button" class="button primary small" data-submit-composer="fix">直接加入待改清单</button>
        </div>
      </div>
    </div>
  </div>`;
}

function crvSnapshotDOMState(modal) {
  const mainScroll = modal.querySelector('#crvMainScroll')?.scrollTop || 0;
  const listScroll = modal.querySelector('.crv-file-list')?.scrollTop || 0;
  modal.querySelectorAll('[data-thread-reply]').forEach(el => {
    const id = el.dataset.threadReply;
    if (id && el.value) codeReviewState.replyDrafts.set(id, el.value);
  });
  const newBody = modal.querySelector('#crvNewCommentBody');
  if (newBody) codeReviewState.composerDraft = newBody.value;
  const globalInput = modal.querySelector('#crvGlobalInstruction');
  if (globalInput) codeReviewState.globalInstruction = globalInput.value;
  const crossFocusInput = modal.querySelector('#crvCrossFocusInput');
  if (crossFocusInput) codeReviewState.crossReviewFocus = crossFocusInput.value;

  const active = document.activeElement;
  let focusSelector = '';
  let selStart = null;
  let selEnd = null;
  let editedValue = null;
  if (active && modal.contains(active)) {
    if (active.id) {
      focusSelector = `#${CSS.escape(active.id)}`;
    } else if (active.dataset?.threadReply) {
      focusSelector = `[data-thread-reply="${CSS.escape(active.dataset.threadReply)}"]`;
    } else if (active.dataset?.threadFixSpec) {
      focusSelector = `[data-thread-fix-spec="${CSS.escape(active.dataset.threadFixSpec)}"]`;
      editedValue = active.value;
    } else if (active.dataset?.threadWontfix) {
      focusSelector = `[data-thread-wontfix="${CSS.escape(active.dataset.threadWontfix)}"]`;
      editedValue = active.value;
    }
    if (typeof active.selectionStart === 'number') {
      selStart = active.selectionStart;
      selEnd = active.selectionEnd;
    }
  }
  return { mainScroll, listScroll, focusSelector, selStart, selEnd, editedValue };
}

function crvRestoreDOMState(modal, snap) {
  if (!snap) return;
  const mainEl = modal.querySelector('#crvMainScroll');
  if (mainEl && snap.mainScroll > 0) mainEl.scrollTop = snap.mainScroll;
  const listEl = modal.querySelector('.crv-file-list');
  if (listEl && snap.listScroll > 0) listEl.scrollTop = snap.listScroll;
  if (snap.focusSelector) {
    const target = modal.querySelector(snap.focusSelector);
    if (target) {
      if (snap.editedValue !== null && target.value !== snap.editedValue) {
        target.value = snap.editedValue;
      }
      target.focus?.();
      if (snap.selStart !== null && typeof target.setSelectionRange === 'function') {
        try { target.setSelectionRange(snap.selStart, snap.selEnd ?? snap.selStart); } catch {}
      }
    }
  }
}

function crvCrossReviewPanelHTML(ov, activeRound) {
  const passes = Array.isArray(ov?.session?.passes) ? ov.session.passes : [];
  const crossReviewing = !!ov?.session?.crossReviewing;
  const crossReviewer = ov?.session?.crossReviewer || '';
  const upstream = ov?.upstreamCoder || '';
  const initialEngine = passes[0]?.engine || ov?.defaultReviewer || '';
  const sameOriginHint = upstream && upstream === initialEngine && passes.length <= 1
    ? `<span class="hui-badge" data-size="sm" data-tone="warn"><span class="hui-badge-label">开发与初审同为 ${escapeHTML(upstream)} · 建议异构交叉复审</span></span>`
    : upstream
      ? `<span class="hui-badge" data-size="sm" data-tone="neutral"><span class="hui-badge-label">上游开发: ${escapeHTML(upstream)}</span></span>`
      : '';
  const passRows = passes.map(p => `<div class="crv-pass-item">
    <div class="crv-pass-head">
      <span class="hui-badge" data-size="sm" data-tone="${p.origin === 'cross_review' ? 'accent' : 'info'}">
        <span class="hui-badge-label">${escapeHTML(p.engine || 'AI')} ${p.origin === 'cross_review' ? '交叉复审' : 'AI 初审'} · ${Number(p.findings || 0)} 项</span>
      </span>
      ${p.model ? `<code class="crv-sub">${escapeHTML(p.model)}${p.effort ? ` (${escapeHTML(p.effort)})` : ''}</code>` : ''}
    </div>
    ${p.summary ? `<div class="crv-pass-summary">${escapeHTML(p.summary)}</div>` : ''}
  </div>`).join('');

  return `<section class="crv-summary-banner crv-cross-panel">
    <div class="crv-cross-top">
      <div class="crv-inline-controls">
        <strong style="margin:0">多 CLI 交叉审核记录</strong>
        ${sameOriginHint}
        ${crossReviewing ? `<span class="hui-badge" data-size="sm" data-tone="info"><span class="hui-lamp"></span><span class="hui-badge-label">${escapeHTML(crossReviewer || '异构 CLI')} 只读交叉审查中…</span></span>` : ''}
      </div>
      <div class="crv-inline-controls">
        ${crvModelSelectHTML('id="crvCrossModelSelect"', codeReviewState.crossReviewModel, crvEngineOfModel(crvSuggestHeterogeneousModel([upstream, initialEngine])))}
        ${crvEffortSelectHTML('id="crvCrossEffortSelect"', codeReviewState.reviewerEffort)}
        <input type="text" class="crv-cross-focus" id="crvCrossFocusInput" value="${escapeHTML(codeReviewState.crossReviewFocus || '')}" placeholder="可选：关注重点（如并发竞态、权限边界）">
        <button type="button" class="button hui-btn-soft small" id="crvRunCrossReviewBtn" ${crossReviewing || activeRound ? 'disabled' : ''}>${crossReviewing ? '交叉审查中…' : '+ 追加异构交叉审查'}</button>
      </div>
    </div>
    ${passRows ? `<div class="crv-pass-list">${passRows}</div>` : (ov?.session?.summary ? `<div class="crv-pass-summary" style="margin-top:8px">${escapeHTML(ov.session.summary)}</div>` : '')}
  </section>`;
}

function paintCodeReviewWorkbench() {
  const modal = document.getElementById('codeReviewModal');
  if (!modal || !codeReviewState.open) return;
  const domSnap = crvSnapshotDOMState(modal);

  const ov = codeReviewState.overview || { rounds: [], threads: [], counts: {} };
  const counts = ov.counts || {};
  const rounds = ov.rounds || [];
  const allThreads = ov.threads || [];
  const visibleThreads = allThreads.filter(t => crvThreadMatchesFilter(t, codeReviewState.filter));
  const files = parseCodeReviewUnifiedDiff(codeReviewState.diffText);
  const run = typeof cachedRun === 'function' ? cachedRun(codeReviewState.runId) : null;
  const nodeDef = (run?.workflowSnapshot?.nodes || []).find(n => n.id === codeReviewState.nodeId);
  const rejectTarget = typeof reworkTarget === 'function' ? reworkTarget(nodeDef, run?.workflowSnapshot?.nodes || []) : null;

  const threadsByFile = new Map();
  const globalThreads = [];
  for (const th of visibleThreads) {
    const key = crvNormalizeThreadPath(th);
    if (!key) {
      globalThreads.push(th);
      continue;
    }
    let matched = files.find(f => f.path === key || f.path.endsWith('/' + key) || key.endsWith('/' + f.path))?.path || key;
    if (!threadsByFile.has(matched)) threadsByFile.set(matched, []);
    threadsByFile.get(matched).push(th);
  }

  // Ensure files with threads still appear even if current Interdiff mode didn't touch them.
  const fileMap = new Map(files.map(f => [f.path, f]));
  for (const [path] of threadsByFile.entries()) {
    if (!fileMap.has(path)) {
      const repo = path.startsWith('sources/') ? path.split('/').slice(0, 2).join('/') : '工作区';
      fileMap.set(path, { path, repository: repo, status: 'M', hunks: [], additions: 0, deletions: 0 });
    }
  }
  const displayFiles = Array.from(fileMap.values());

  const byRepo = new Map();
  for (const f of displayFiles) {
    const repo = f.repository || '工作区';
    if (!byRepo.has(repo)) byRepo.set(repo, []);
    byRepo.get(repo).push(f);
  }

  let sidebarHTML = '';
  for (const [repo, repoFiles] of byRepo.entries()) {
    sidebarHTML += `<div class="crv-repo-label">${escapeHTML(repo)}</div>`;
    for (const f of repoFiles) {
      const fThreads = threadsByFile.get(f.path) || [];
      const shortName = repo !== '工作区' && f.path.startsWith(repo + '/') ? f.path.slice(repo.length + 1) : f.path;
      sidebarHTML += `<button type="button" class="crv-file-item${codeReviewState.activeFile === f.path ? ' is-active' : ''}" data-scroll-file="${escapeHTML(f.path)}" title="${escapeHTML(f.path)}">
        <span class="crv-file-status is-${escapeHTML(f.status || 'M')}">${escapeHTML(f.status || 'M')}</span>
        <span class="crv-file-name">${escapeHTML(shortName)}</span>
        <span class="crv-file-stat">
          ${f.additions ? `<i class="crv-add">+${f.additions}</i>` : ''}
          ${f.deletions ? `<i class="crv-del">−${f.deletions}</i>` : ''}
        </span>
        ${fThreads.length ? `<span class="crv-thread-count">${fThreads.length}</span>` : ''}
      </button>`;
    }
  }

  const roundButtons = rounds.map(r => {
    const active = codeReviewState.diffMode === 'round' && codeReviewState.diffRound === r.number;
    return `<button type="button" class="crv-mode-btn${active ? ' is-active' : ''}" data-diff-mode="round" data-round="${r.number}">Round #${r.number} 增量 (${escapeHTML(r.executor)})</button>`;
  }).join('');

  const activeRound = rounds.find(r => r.status === 'running') || (ov.session?.phase === 'fixing' ? rounds[rounds.length - 1] : null);
  const confirmedCount = counts.confirmedFix || 0;
  const nextRoundNum = (ov.session?.currentRound || rounds.length || 0) + 1;

  const filesMainHTML = displayFiles.length ? displayFiles.map(file => {
    const fThreads = threadsByFile.get(file.path) || [];
    const byLine = new Map();
    const fileTopThreads = [];
    const lineSet = new Set();
    for (const h of file.hunks || []) {
      for (const l of h.lines || []) {
        if (l.newNo > 0) lineSet.add(`R:${l.newNo}`);
        if (l.oldNo > 0 && !l.newNo) lineSet.add(`L:${l.oldNo}`);
      }
    }
    for (const th of fThreads) {
      const targetLine = th.endLine || th.startLine || 0;
      const key = `${th.side === 'LEFT' ? 'L' : 'R'}:${targetLine}`;
      if (targetLine > 0 && lineSet.has(key)) {
        if (!byLine.has(key)) byLine.set(key, []);
        byLine.get(key).push(th);
      } else {
        fileTopThreads.push(th);
      }
    }

    const fileCompTop = codeReviewState.composer && !codeReviewState.composer.global &&
      codeReviewState.composer.path === file.path && !codeReviewState.composer.startLine
      ? crvInlineComposerHTML(codeReviewState.composer) : '';

    const hunksHTML = (file.hunks || []).length ? file.hunks.map(hunk => {
      const rows = hunk.lines.map(line => {
        const side = line.kind === 'del' ? 'LEFT' : 'RIGHT';
        const lineNo = line.kind === 'del' ? line.oldNo : line.newNo;
        const key = `${side === 'LEFT' ? 'L' : 'R'}:${lineNo}`;
        const attached = byLine.get(key) || [];
        const hasComp = codeReviewState.composer && !codeReviewState.composer.global &&
          codeReviewState.composer.path === file.path &&
          codeReviewState.composer.startLine === lineNo &&
          codeReviewState.composer.side === side;
        const prefix = line.kind === 'add' ? '+' : line.kind === 'del' ? '-' : ' ';
        return `<div class="crv-line is-${line.kind}">
          <span class="crv-ln">${line.oldNo || ''}</span>
          <span class="crv-ln">${line.newNo || ''}</span>
          <span class="crv-gutter-act">
            ${lineNo ? `<button type="button" class="crv-add-comment-btn" title="在此行添加评论或讨论" data-line-comment="${escapeHTML(file.path)}" data-line="${lineNo}" data-side="${side}" data-snippet="${escapeHTML(line.text || '')}">+</button>` : ''}
          </span>
          <span class="crv-code">${escapeHTML(prefix + (line.text || ''))}</span>
        </div>
        ${attached.length ? `<div class="crv-thread-slot">${attached.map(crvThreadCardHTML).join('')}</div>` : ''}
        ${hasComp ? crvInlineComposerHTML(codeReviewState.composer) : ''}`;
      }).join('');
      return `<div class="crv-hunk-head">${escapeHTML(hunk.header)}</div>${rows}`;
    }).join('') : `<div class="crv-hunk-head">当前 Diff 视图下该文件无差异行（可切换至「全部改动」查看完整代码上下文）</div>`;

    return `<section class="crv-file-card" data-file-card="${escapeHTML(file.path)}">
      <header class="crv-file-head">
        <span class="crv-file-path">${escapeHTML(file.path)}</span>
        <div class="crv-inline-controls">
          <span class="crv-file-stat">
            ${file.additions ? `<i class="crv-add">+${file.additions}</i>` : ''}
            ${file.deletions ? `<i class="crv-del">−${file.deletions}</i>` : ''}
          </span>
          <button type="button" class="button ghost small" data-file-comment="${escapeHTML(file.path)}">+ 文件评论</button>
        </div>
      </header>
      ${fileCompTop}
      ${fileTopThreads.length ? `<div class="crv-thread-slot">${fileTopThreads.map(crvThreadCardHTML).join('')}</div>` : ''}
      <div class="crv-diff-table">${hunksHTML}</div>
    </section>`;
  }).join('') : `<div class="crv-empty"><b>当前视图没有代码差异</b><p>你可以切换上方 Diff 范围，或点击左侧「+ 新建全局意见」直接下达修改要求。</p></div>`;

  const statusBadge = activeRound
    ? `<span class="hui-badge" data-size="sm" data-tone="info"><span class="hui-lamp"></span><span class="hui-badge-label">Round #${activeRound.number} 修改中 (${escapeHTML(activeRound.executor)})</span></span>`
    : `<span class="hui-badge" data-size="sm" data-tone="warn"><span class="hui-badge-label">已执行 ${rounds.length} 轮修改 · ${counts.open || 0} 条待议</span></span>`;

  modal.innerHTML = `<div class="crv-shell">
    <header class="crv-head">
      <div class="crv-title-group">
        <h2>${escapeHTML(nodeDef?.name || '代码评审与修订')}</h2>
        <span class="crv-sub">${escapeHTML(codeReviewState.runId)}</span>
        ${statusBadge}
      </div>
      <div class="crv-diff-modes" role="tablist" aria-label="代码差异对比基线">
        <button type="button" class="crv-mode-btn${codeReviewState.diffMode === 'full' ? ' is-active' : ''}" data-diff-mode="full">全部改动 (vs 基线)</button>
        ${rounds.length ? `<button type="button" class="crv-mode-btn${codeReviewState.diffMode === 'since_initial' ? ' is-active' : ''}" data-diff-mode="since_initial">评审期累计改动</button>` : ''}
        ${roundButtons}
      </div>
      <div class="crv-head-actions">
        <button type="button" class="button ghost small" data-crv-refresh>刷新</button>
        <button type="button" class="button ghost small" data-crv-vscode>在 VS Code 手改</button>
        ${rejectTarget ? `<button type="button" class="button ghost small" data-crv-reject="${escapeHTML(rejectTarget.id)}" data-target-name="${escapeHTML(rejectTarget.name)}">退回「${escapeHTML(rejectTarget.name)}」</button>` : ''}
        <button type="button" class="button primary small" data-crv-approve ${activeRound ? 'disabled' : ''}>完成评审并继续</button>
        <button type="button" class="button ghost small" data-crv-close aria-label="关闭">关闭</button>
      </div>
    </header>

    <div class="crv-body">
      <aside class="crv-sidebar">
        <div class="crv-filters">
          <button type="button" class="crv-filter-chip${codeReviewState.filter === 'all' ? ' is-active' : ''}" data-crv-filter="all">全部 ${counts.total || 0}</button>
          <button type="button" class="crv-filter-chip${codeReviewState.filter === 'open' ? ' is-active' : ''}" data-crv-filter="open">待讨论 ${counts.open || 0}</button>
          <button type="button" class="crv-filter-chip${codeReviewState.filter === 'confirmed_fix' ? ' is-active' : ''}" data-crv-filter="confirmed_fix">待修改 ${confirmedCount}</button>
          <button type="button" class="crv-filter-chip${codeReviewState.filter === 'fixed' ? ' is-active' : ''}" data-crv-filter="fixed">已改/已结 ${(counts.fixedPendingCheck || 0) + (counts.resolved || 0)}</button>
          <button type="button" class="crv-filter-chip${codeReviewState.filter === 'wont_fix' ? ' is-active' : ''}" data-crv-filter="wont_fix">不改 ${counts.wontFix || 0}</button>
        </div>
        <div style="padding:8px 10px;border-bottom:1px solid var(--hui-border-soft)">
          <button type="button" class="button ghost small" style="width:100%" data-global-comment>+ 新建全局讨论 / 修改要求</button>
        </div>
        <div class="crv-file-list">${sidebarHTML || '<div class="crv-sub" style="padding:12px">暂无变更文件</div>'}</div>
      </aside>

      <main class="crv-main" id="crvMainScroll">
        ${crvCrossReviewPanelHTML(ov, activeRound)}
        ${ov.session?.summary && !(ov.session?.passes?.length) ? `<div class="crv-summary-banner"><strong>AI 初审总览</strong>${escapeHTML(ov.session.summary)}</div>` : ''}
        ${codeReviewState.composer?.global ? crvInlineComposerHTML(codeReviewState.composer) : ''}
        ${globalThreads.length ? `<section class="crv-file-card"><header class="crv-file-head"><span class="crv-file-path">全局评审与架构讨论</span></header><div class="crv-thread-slot">${globalThreads.map(crvThreadCardHTML).join('')}</div></section>` : ''}
        ${filesMainHTML}
      </main>
    </div>

    <footer class="crv-foot">
      <div class="crv-foot-left">
        <span class="hui-badge" data-tone="${confirmedCount ? 'accent' : 'neutral'}">
          <span class="hui-badge-label">已确认 ${confirmedCount} 项待修改</span>
        </span>
        <input type="text" class="crv-global-note" id="crvGlobalInstruction" value="${escapeHTML(codeReviewState.globalInstruction)}" placeholder="可选：补充本轮全局修改指令（即使未勾选单条评论也可直接驱动修改）">
      </div>
      <div class="crv-foot-right">
        <div class="crv-inline-controls">
          <span class="crv-sub">修复 Coder:</span>
          ${crvModelSelectHTML('id="crvCoderModelSelect"', codeReviewState.coderModel, ov.defaultCoder)}
          ${crvEffortSelectHTML('id="crvCoderEffortSelect"', codeReviewState.coderEffort)}
        </div>
        <label class="crv-switch-label">
          <input type="checkbox" role="switch" id="crvAutoVerifySwitch" ${codeReviewState.autoVerifyFix ? 'checked' : ''}>
          <span>改后自动增量复核</span>
        </label>
        ${activeRound
          ? `<span class="crv-sub">${escapeHTML(activeRound.activity || '正在执行修改…')}</span>
             <button type="button" class="button danger-outline small" data-cancel-round="${escapeHTML(activeRound.id)}">取消本轮修改</button>`
          : `<button type="button" class="button primary" id="crvRunFixBtn" ${codeReviewState.busy ? 'disabled' : ''}>执行第 ${nextRoundNum} 轮修改${confirmedCount ? ` (${confirmedCount} 项)` : ''}</button>`
        }
      </div>
    </footer>
  </div>`;

  if (window.AgentFlowHarnessIcons?.hydrate) {
    window.AgentFlowHarnessIcons.hydrate(modal);
  }
  bindCodeReviewWorkbenchEvents(modal);
  crvRestoreDOMState(modal, domSnap);
}

function bindCodeReviewWorkbenchEvents(modal) {
  const { runId, nodeId } = codeReviewState;
  modal.querySelector('[data-crv-close]')?.addEventListener('click', closeCodeReviewWorkbench);
  modal.querySelector('[data-crv-refresh]')?.addEventListener('click', () => refreshCodeReviewData(true));
  modal.querySelector('[data-crv-vscode]')?.addEventListener('click', () => {
    if (typeof openVSCodeWindow === 'function' && openVSCodeWindow(runId)) return;
    window.open(`/vscode.html?run=${encodeURIComponent(runId)}`, '_blank');
  });

  modal.querySelectorAll('[data-diff-mode]').forEach(btn => btn.onclick = async () => {
    codeReviewState.diffMode = btn.dataset.diffMode;
    codeReviewState.diffRound = Number(btn.dataset.round || 0);
    await loadCodeReviewDiff();
    paintCodeReviewWorkbench();
  });

  modal.querySelectorAll('[data-crv-filter]').forEach(btn => btn.onclick = () => {
    codeReviewState.filter = btn.dataset.crvFilter;
    paintCodeReviewWorkbench();
  });

  modal.querySelectorAll('[data-scroll-file]').forEach(btn => btn.onclick = () => {
    const path = btn.dataset.scrollFile;
    codeReviewState.activeFile = path;
    const card = modal.querySelector(`[data-file-card="${CSS.escape(path)}"]`);
    card?.scrollIntoView?.({ behavior: 'smooth', block: 'start' });
  });

  modal.querySelector('[data-global-comment]')?.addEventListener('click', () => {
    codeReviewState.composer = { global: true };
    paintCodeReviewWorkbench();
    modal.querySelector('#crvNewCommentBody')?.focus();
  });

  modal.querySelectorAll('[data-file-comment]').forEach(btn => btn.onclick = () => {
    codeReviewState.composer = { path: btn.dataset.fileComment, startLine: 0, endLine: 0, side: 'RIGHT' };
    paintCodeReviewWorkbench();
    modal.querySelector('#crvNewCommentBody')?.focus();
  });

  modal.querySelectorAll('[data-line-comment]').forEach(btn => btn.onclick = () => {
    const line = Number(btn.dataset.line || 0);
    codeReviewState.composer = {
      path: btn.dataset.lineComment,
      startLine: line,
      endLine: line,
      side: btn.dataset.side || 'RIGHT',
      snippet: btn.dataset.snippet || '',
    };
    paintCodeReviewWorkbench();
    modal.querySelector('#crvNewCommentBody')?.focus();
  });

  modal.querySelector('[data-cancel-composer]')?.addEventListener('click', () => {
    codeReviewState.composer = null;
    codeReviewState.composerDraft = '';
    paintCodeReviewWorkbench();
  });

  const newCommentTextarea = modal.querySelector('#crvNewCommentBody');
  if (newCommentTextarea) {
    newCommentTextarea.oninput = () => { codeReviewState.composerDraft = newCommentTextarea.value; };
  }
  modal.querySelectorAll('[data-thread-reply]').forEach(textarea => {
    textarea.oninput = () => {
      const id = textarea.dataset.threadReply;
      if (!id) return;
      if (textarea.value) codeReviewState.replyDrafts.set(id, textarea.value);
      else codeReviewState.replyDrafts.delete(id);
    };
  });

  modal.querySelectorAll('[data-submit-composer]').forEach(btn => btn.onclick = async () => {
    const body = String(modal.querySelector('#crvNewCommentBody')?.value || '').trim();
    if (!body) return toast('请输入评论内容', 'err');
    const reviewerModel = modal.querySelector('#crvNewCommentReviewer')?.value || codeReviewState.reviewerModel;
    if (reviewerModel) {
      codeReviewState.reviewerModel = reviewerModel;
      try { localStorage.setItem('agentflow.crv.reviewerModel', reviewerModel); } catch {}
    }
    const mode = btn.dataset.submitComposer;
    const comp = codeReviewState.composer || {};
    btn.disabled = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads`, {
        method: 'POST',
        body: JSON.stringify({
          path: comp.path || '',
          side: comp.side || 'RIGHT',
          startLine: comp.startLine || 0,
          endLine: comp.endLine || 0,
          anchorSnippet: comp.snippet || '',
          body,
          status: mode === 'fix' ? 'confirmed_fix' : 'open',
          agreedFix: mode === 'fix' ? body : '',
          askReviewer: mode === 'argue',
          reviewerModel: mode === 'argue' ? reviewerModel : '',
        }),
      });
      codeReviewState.composer = null;
      codeReviewState.composerDraft = '';
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      btn.disabled = false;
    }
  });

  modal.querySelectorAll('[data-thread-fix-spec]').forEach(input => input.onchange = async () => {
    const id = input.dataset.threadFixSpec;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: JSON.stringify({ agreedFix: input.value }),
      });
      await refreshCodeReviewData(false);
    } catch (e) {
      toast(e.message, 'err');
    }
  });

  modal.querySelectorAll('[data-thread-wontfix]').forEach(input => input.onchange = async () => {
    const id = input.dataset.threadWontfix;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: JSON.stringify({ wontFixReason: input.value }),
      });
    } catch (e) {
      toast(e.message, 'err');
    }
  });

  modal.querySelectorAll('[data-thread-status]').forEach(btn => btn.onclick = async () => {
    const id = btn.dataset.threadStatus;
    const nextStatus = btn.dataset.status;
    const specInput = modal.querySelector(`[data-thread-fix-spec="${CSS.escape(id)}"]`);
    const payload = { status: nextStatus };
    if (specInput) payload.agreedFix = specInput.value;
    btn.disabled = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: JSON.stringify(payload),
      });
      await refreshCodeReviewData(false);
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      btn.disabled = false;
    }
  });

  modal.querySelectorAll('[data-send-argue]').forEach(btn => btn.onclick = async () => {
    const id = btn.dataset.sendArgue;
    const textarea = modal.querySelector(`[data-thread-reply="${CSS.escape(id)}"]`);
    const reviewerSel = modal.querySelector(`[data-thread-reviewer="${CSS.escape(id)}"]`);
    const effortSel = modal.querySelector(`[data-thread-effort="${CSS.escape(id)}"]`);
    const body = String(textarea?.value || '').trim();
    if (!body) return toast('请先输入你的观点或问题', 'err');
    const model = reviewerSel?.value || codeReviewState.reviewerModel;
    const effort = effortSel?.value || codeReviewState.reviewerEffort || '';
    if (model) {
      codeReviewState.reviewerModel = model;
      try { localStorage.setItem('agentflow.crv.reviewerModel', model); } catch {}
    }
    codeReviewState.reviewerEffort = effort;
    try { localStorage.setItem('agentflow.crv.reviewerEffort', effort); } catch {}
    btn.disabled = true;
    const oldText = btn.textContent;
    btn.textContent = 'AI 核实回复中…';
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads/${encodeURIComponent(id)}/argue`, {
        method: 'POST',
        body: JSON.stringify({ body, model, effort }),
      });
      codeReviewState.replyDrafts.delete(id);
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      btn.disabled = false;
      btn.textContent = oldText;
    }
  });

  modal.querySelectorAll('[data-second-opinion]').forEach(btn => btn.onclick = async () => {
    const id = btn.dataset.secondOpinion;
    const model = btn.dataset.secondModel || crvSuggestHeterogeneousModel([]);
    const effort = modal.querySelector(`[data-thread-effort="${CSS.escape(id)}"]`)?.value || codeReviewState.reviewerEffort || '';
    const promptText = '请作为独立异构 Reviewer，结合当前源码上下文交叉核实上述问题是否真实成立、严重度与修改方案是否合理，并给出你的独立第二意见。';
    btn.disabled = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/threads/${encodeURIComponent(id)}/argue`, {
        method: 'POST',
        body: JSON.stringify({ body: promptText, model, effort }),
      });
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      btn.disabled = false;
    }
  });

  const crossModelSelect = modal.querySelector('#crvCrossModelSelect');
  if (crossModelSelect) crossModelSelect.onchange = () => {
    codeReviewState.crossReviewModel = crossModelSelect.value;
    try { localStorage.setItem('agentflow.crv.crossReviewModel', crossModelSelect.value); } catch {}
  };
  const crossEffortSelect = modal.querySelector('#crvCrossEffortSelect');
  if (crossEffortSelect) crossEffortSelect.onchange = () => {
    codeReviewState.reviewerEffort = crossEffortSelect.value;
    try { localStorage.setItem('agentflow.crv.reviewerEffort', crossEffortSelect.value); } catch {}
  };
  const crossFocusInput = modal.querySelector('#crvCrossFocusInput');
  if (crossFocusInput) crossFocusInput.oninput = () => { codeReviewState.crossReviewFocus = crossFocusInput.value; };

  modal.querySelector('#crvRunCrossReviewBtn')?.addEventListener('click', async e => {
    const btn = e.currentTarget;
    const model = crossModelSelect?.value || codeReviewState.crossReviewModel;
    const effort = crossEffortSelect?.value || codeReviewState.reviewerEffort || '';
    const focus = String(crossFocusInput?.value || codeReviewState.crossReviewFocus || '').trim();
    if (model) {
      codeReviewState.crossReviewModel = model;
      try { localStorage.setItem('agentflow.crv.crossReviewModel', model); } catch {}
    }
    btn.disabled = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/cross-review`, {
        method: 'POST',
        body: JSON.stringify({ model, effort, focus }),
      });
      codeReviewState.crossReviewFocus = '';
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (err) {
      toast(err.message, 'err');
    } finally {
      btn.disabled = false;
    }
  });

  const globalInput = modal.querySelector('#crvGlobalInstruction');
  if (globalInput) globalInput.oninput = () => { codeReviewState.globalInstruction = globalInput.value; };

  const coderSelect = modal.querySelector('#crvCoderModelSelect');
  if (coderSelect) coderSelect.onchange = () => {
    codeReviewState.coderModel = coderSelect.value;
    try { localStorage.setItem('agentflow.crv.coderModel', coderSelect.value); } catch {}
  };
  const coderEffortSelect = modal.querySelector('#crvCoderEffortSelect');
  if (coderEffortSelect) coderEffortSelect.onchange = () => {
    codeReviewState.coderEffort = coderEffortSelect.value;
    try { localStorage.setItem('agentflow.crv.coderEffort', coderEffortSelect.value); } catch {}
  };

  const autoSwitch = modal.querySelector('#crvAutoVerifySwitch');
  if (autoSwitch) autoSwitch.onchange = () => { codeReviewState.autoVerifyFix = autoSwitch.checked; };

  modal.querySelector('#crvRunFixBtn')?.addEventListener('click', async e => {
    const btn = e.currentTarget;
    const instruction = String(codeReviewState.globalInstruction || '').trim();
    const confirmedCount = codeReviewState.overview?.counts?.confirmedFix || 0;
    if (!confirmedCount && !instruction) {
      return toast('请先将需要修改的评论标为「确认待改」，或在下方输入全局修改指令', 'err');
    }
    const model = coderSelect?.value || codeReviewState.coderModel;
    const effort = coderEffortSelect?.value || codeReviewState.coderEffort || '';
    btn.disabled = true;
    codeReviewState.busy = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/rounds`, {
        method: 'POST',
        body: JSON.stringify({
          model,
          effort,
          reviewerModel: codeReviewState.reviewerModel,
          instruction,
          autoVerifyFix: codeReviewState.autoVerifyFix,
        }),
      });
      codeReviewState.globalInstruction = '';
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (err) {
      toast(err.message, 'err');
    } finally {
      codeReviewState.busy = false;
      btn.disabled = false;
    }
  });

  modal.querySelectorAll('[data-cancel-round]').forEach(btn => btn.onclick = async () => {
    btn.disabled = true;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}/code-review/rounds/${encodeURIComponent(btn.dataset.cancelRound)}/cancel`, {
        method: 'POST',
      });
      await refreshCodeReviewData(false);
      syncCodeReviewPolling();
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      btn.disabled = false;
    }
  });

  modal.querySelector('[data-crv-reject]')?.addEventListener('click', async e => {
    const target = e.currentTarget.dataset.crvReject;
    const targetName = e.currentTarget.dataset.targetName || target;
    const reason = await afPrompt({
      title: `退回上游「${targetName}」重做`,
      message: `发现接口契约或方向性问题时可退回「${targetName}」重跑。请输入退回原因：`,
      defaultValue: '代码评审发现上游规格需调整，退回重做',
    });
    if (reason === null || reason === undefined) return;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/reject`, {
        method: 'POST',
        body: JSON.stringify({ nodeId, targetId: target, reason: String(reason).trim() }),
      });
      closeCodeReviewWorkbench();
      toast(`已退回「${targetName}」`, 'ok');
      if (typeof renderApprovals === 'function') renderApprovals(true);
      if (typeof refreshRuns === 'function') refreshRuns(true);
    } catch (err) {
      toast(err.message, 'err');
    }
  });

  modal.querySelector('[data-crv-approve]')?.addEventListener('click', async () => {
    const pendingFixes = codeReviewState.overview?.counts?.confirmedFix || 0;
    const confirmMsg = pendingFixes > 0
      ? `当前还有 ${pendingFixes} 项「已确认待改」尚未执行修改。确定直接结束代码评审并继续下游节点吗？`
      : '确认当前代码与评审结论无误，归档 code-review.md 并继续下游流程？';
    if (!await afConfirm({ title: '完成代码评审', message: confirmMsg, confirmText: '完成并继续' })) return;
    try {
      await api(`/api/runs/${encodeURIComponent(runId)}/approve`, {
        method: 'POST',
        body: JSON.stringify({ nodeId, context: String(codeReviewState.globalInstruction || '').trim() }),
      });
      closeCodeReviewWorkbench();
      toast('代码评审已完成，流程继续推进', 'ok');
      if (typeof startLiveRun === 'function') startLiveRun(runId);
      if (typeof renderApprovals === 'function') renderApprovals(true);
      if (typeof refreshRuns === 'function') refreshRuns(true);
      if (typeof state !== 'undefined' && state.drawerOpen && state.issueDetailData?.issue && typeof openIssueDetail === 'function') {
        openIssueDetail(state.issueDetailData.issue.id, 'sop');
      }
    } catch (err) {
      toast(err.message, 'err');
    }
  });
}
