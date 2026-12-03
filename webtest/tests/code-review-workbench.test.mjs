import test from 'node:test';
import assert from 'node:assert/strict';
import { chooseOption, loadApp, settle } from '../lib/load-app.mjs';

const SAMPLE_FULL_DIFF = [
  'diff --git a/sources/backend/api.go b/sources/backend/api.go',
  'index 1111111..2222222 100644',
  '--- a/sources/backend/api.go',
  '+++ b/sources/backend/api.go',
  '@@ -1,4 +1,5 @@',
  ' package backend',
  ' ',
  ' func Serve(user *User) string {',
  '-  return "ok"',
  '+  return user.Name',
  '+  // added line',
  ' }',
  'diff --git a/sources/frontend/App.tsx b/sources/frontend/App.tsx',
  'new file mode 100644',
  '--- /dev/null',
  '+++ b/sources/frontend/App.tsx',
  '@@ -0,0 +1,3 @@',
  '+export function App() {',
  '+  return <div>Hello</div>;',
  '+}',
].join('\n');

const SAMPLE_ROUND1_DIFF = [
  'diff --git a/sources/backend/api.go b/sources/backend/api.go',
  'index 2222222..3333333 100644',
  '--- a/sources/backend/api.go',
  '+++ b/sources/backend/api.go',
  '@@ -1,5 +1,8 @@',
  ' package backend',
  ' ',
  ' func Serve(user *User) string {',
  '+  if user == nil {',
  '+    return "guest"',
  '+  }',
  '   return user.Name',
  ' }',
].join('\n');

test('PR code review workbench supports inline argue across backends, fix rounds, interdiff, and completion', async (t) => {
  const app = await loadApp();
  t.after(app.close);

  const run = {
    id: 'cr-run-1',
    projectId: 'project-1',
    status: 'waiting',
    workflowId: 'generic-requirement-development',
    createdAt: '2026-11-30T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: {
      id: 'generic-requirement-development',
      name: '需求开发 SOP',
      version: 8,
      revision: 8,
      nodes: [
        { id: 'backend-implement', name: '后端开发', type: 'agent', launchGroup: 'backend' },
        { id: 'frontend-implement', name: '前端开发', type: 'agent', launchGroup: 'frontend' },
        { id: 'code-review', name: '代码评审与修订', type: 'agent', interactionMode: 'code_review', rejectTo: 'backend-implement' },
        { id: 'qa', name: '自测与联调', type: 'agent' },
      ],
      edges: [
        { source: 'backend-implement', target: 'code-review', when: 'success' },
        { source: 'frontend-implement', target: 'code-review', when: 'success' },
        { source: 'code-review', target: 'qa', when: 'success' },
      ],
    },
    nodes: {
      'backend-implement': { status: 'succeeded' },
      'frontend-implement': { status: 'succeeded' },
      'code-review': {
        status: 'waiting_approval',
        attempt: 1,
        reworkCount: 0,
        activity: '等待代码评审与修订（AI 初审提出 1 条意见）',
      },
      qa: { status: 'pending' },
    },
  };

  let threads = [
    {
      id: 'crt-1',
      sessionId: 'crv-1',
      runId: 'cr-run-1',
      nodeId: 'code-review',
      repository: 'sources/backend',
      path: 'sources/backend/api.go',
      side: 'RIGHT',
      startLine: 4,
      endLine: 4,
      severity: 'blocker',
      origin: 'ai_review',
      status: 'open',
      title: 'user 可能为 nil',
      agreedFix: '判空返回空串',
      comments: [
        {
          id: 'crc-1',
          threadId: 'crt-1',
          authorKind: 'ai_reviewer',
          engine: 'codex',
          model: 'gpt-5.4',
          body: '直接访问 user.Name 可能引发空指针异常。',
        },
      ],
    },
  ];
  let rounds = [];
  let argueCalls = [];
  let roundCalls = [];
  let crossCalls = [];
  let passes = [{ engine: 'codex', origin: 'initial', findings: 1, summary: '初审发现 1 处阻断问题。' }];
  let approvedPayloads = [];

  const computeCounts = () => ({
    total: threads.length,
    open: threads.filter(x => x.status === 'open').length,
    confirmedFix: threads.filter(x => x.status === 'confirmed_fix').length,
    fixing: threads.filter(x => x.status === 'fixing').length,
    fixedPendingCheck: threads.filter(x => x.status === 'fixed_pending_check').length,
    resolved: threads.filter(x => x.status === 'resolved').length,
    wontFix: threads.filter(x => x.status === 'wont_fix').length,
    rounds: rounds.length,
  });

  app.router.get('/api/assistant/models', {
    default: 'codex:gpt-5.4',
    engines: [
      { id: 'codex', name: 'Codex', configured: true },
      { id: 'cursor', name: 'Cursor', configured: true },
      { id: 'agy', name: 'Antigravity', configured: true },
      { id: 'claude-code', name: 'Claude Code', configured: true },
    ],
    models: [
      { id: 'codex:gpt-5.4', name: 'GPT-5.4', engine: 'codex', family: 'gpt' },
      { id: 'claude-code:claude-sonnet-4-6', name: 'Claude Sonnet 4.6', engine: 'claude-code', family: 'claude' },
      { id: 'cursor:claude-4-sonnet', name: 'Cursor Sonnet', engine: 'cursor', family: 'claude' },
      { id: 'agy:gemini-3.8-flash-medium', name: 'Gemini 3.8 Flash', engine: 'agy', family: 'gemini' },
    ],
  });
  app.router.get('/api/runs/cr-run-1', run);
  app.router.get('/api/runs/cr-run-1/nodes/code-review/code-review', () => ({
    session: { id: 'crv-1', runId: 'cr-run-1', nodeId: 'code-review', phase: 'deliberating', currentRound: rounds.length, autoVerifyFix: true, summary: '初审发现 1 处阻断问题。', passes },
    rounds,
    threads,
    counts: computeCounts(),
    defaultReviewer: 'codex',
    defaultCoder: 'claude-code',
    upstreamCoder: 'codex',
    readyClis: ['codex', 'cursor', 'agy'],
  }));
  app.router.get(/^\/api\/runs\/cr-run-1\/nodes\/code-review\/code-review\/diff/, (req) => {
    if (req.url.searchParams.get('mode') === 'round') {
      return { diff: SAMPLE_ROUND1_DIFF, truncated: false, mode: 'round', round: 1 };
    }
    return { diff: SAMPLE_FULL_DIFF, truncated: false, mode: 'full', round: 0 };
  });
  app.router.post('/api/runs/cr-run-1/nodes/code-review/code-review/threads/crt-1/argue', (req) => {
    const body = req.body || {};
    argueCalls.push(body);
    threads[0].agreedFix = '当 user == nil 时返回 guest';
    threads[0].comments.push(
      { id: 'crc-2', threadId: 'crt-1', authorKind: 'human', body: body.body },
      { id: 'crc-3', threadId: 'crt-1', authorKind: 'ai_reviewer', engine: 'claude-code', model: 'claude-sonnet-4-6', body: '同意，返回 guest 语义更清晰。' },
    );
    return threads[0];
  });
  app.router.patch('/api/runs/cr-run-1/nodes/code-review/code-review/threads/crt-1', (req) => {
    const body = req.body || {};
    if (body.status) threads[0].status = body.status;
    if (body.agreedFix !== undefined) threads[0].agreedFix = body.agreedFix;
    return threads[0];
  });
  app.router.post('/api/runs/cr-run-1/nodes/code-review/code-review/rounds', (req) => {
    const body = req.body || {};
    roundCalls.push(body);
    const rd = {
      id: 'crr-1',
      number: 1,
      status: 'succeeded',
      executor: 'cursor',
      model: 'claude-4-sonnet',
      summary: '已补充 guest 判空',
    };
    rounds.push(rd);
    threads[0].status = 'fixed_pending_check';
    threads[0].lastFixedRound = 1;
    return rd;
  });
  app.router.post('/api/runs/cr-run-1/nodes/code-review/code-review/cross-review', (req) => {
    const body = req.body || {};
    crossCalls.push(body);
    passes.push({ engine: 'agy', model: 'gemini-3.8-flash-medium', origin: 'cross_review', findings: 1, summary: 'Antigravity 交叉审查补充 1 处建议。' });
    threads.push({
      id: 'crt-2',
      sessionId: 'crv-1',
      runId: 'cr-run-1',
      nodeId: 'code-review',
      repository: 'sources/frontend',
      path: 'sources/frontend/App.tsx',
      side: 'RIGHT',
      startLine: 2,
      endLine: 2,
      severity: 'nit',
      origin: 'cross_review',
      status: 'open',
      title: 'Greeting 参数可补充默认类型约束',
      agreedFix: '',
      comments: [{ id: 'crc-cross-1', threadId: 'crt-2', authorKind: 'ai_reviewer', engine: 'agy', model: 'gemini-3.8-flash-medium', body: '建议约束 name 非空白串。' }],
    });
    return { id: 'crv-1', passes };
  });
  app.router.post('/api/runs/cr-run-1/approve', (req) => {
    approvedPayloads.push(req.body || {});
    return { ok: true };
  });
  app.router.get('/api/runs', []);
  app.router.get('/api/tasks', []);
  app.router.get('/api/issues', []);

  app.evaluate(`
    state.currentUser = { id: 7, loginName: 'reviewer' };
    state.data.runs = ${JSON.stringify([run])};
    state.data.tasks = [];
    state.data.issues = [];
  `);

  await app.evaluate(`renderApprovals(true)`);
  const card = app.document.querySelector('#approvalList .ap-card');
  assert.ok(card, 'approval card rendered');
  const openBtn = card.querySelector('[data-open-code-review="cr-run-1"]');
  assert.ok(openBtn, 'card shows Open Code Review button');
  assert.match(openBtn.textContent, /代码评审台/);

  // Open PR Code Review Workbench
  openBtn.click();
  await settle(12);

  const modal = app.document.querySelector('#codeReviewModal');
  assert.ok(modal && !modal.hidden, 'code review modal opened');
  assert.match(modal.textContent, /初审发现 1 处阻断问题/);
  assert.match(modal.textContent, /user 可能为 nil/);
  assert.match(modal.textContent, /App\.tsx/);

  // Argue on thread crt-1 switching Reviewer Backend to Claude Code
  const replyInput = modal.querySelector('[data-thread-reply="crt-1"]');
  replyInput.value = '为空时应该返回 guest 而不是空字符串';
  chooseOption(modal.querySelector('[data-thread-reviewer="crt-1"]'), 'claude-code:claude-sonnet-4-6');
  modal.querySelector('[data-send-argue="crt-1"]').click();
  await settle(12);

  assert.equal(argueCalls.length, 1);
  assert.equal(argueCalls[0].model, 'claude-code:claude-sonnet-4-6');
  assert.match(modal.textContent, /同意，返回 guest 语义更清晰/);

  // Trigger Antigravity (agy) cross-review pass inside the same workbench
  chooseOption(modal.querySelector('#crvCrossModelSelect'), 'agy:gemini-3.8-flash-medium');
  modal.querySelector('#crvCrossFocusInput').value = '前端 Props 边界';
  modal.querySelector('#crvCrossFocusInput').dispatchEvent(new app.window.Event('input', { bubbles: true }));
  modal.querySelector('#crvRunCrossReviewBtn').click();
  await settle(12);
  assert.equal(crossCalls.length, 1);
  assert.equal(crossCalls[0].model, 'agy:gemini-3.8-flash-medium');
  assert.equal(crossCalls[0].focus, '前端 Props 边界');
  assert.match(modal.textContent, /交叉复审/);
  assert.match(modal.textContent, /Greeting 参数可补充默认类型约束/);

  // Clicking wont_fix renders reason input even when wontFixReason starts empty
  modal.querySelector('[data-thread-status="crt-1"][data-status="wont_fix"]').click();
  await settle(10);
  assert.ok(modal.querySelector('[data-thread-wontfix="crt-1"]'), 'wont_fix reason input rendered immediately');

  // Draft text in reply box survives background polling / refresh repaints
  const liveReply = modal.querySelector('[data-thread-reply="crt-1"]');
  liveReply.value = '正在输入但尚未发送的草稿';
  liveReply.dispatchEvent(new app.window.Event('input', { bubbles: true }));
  await app.evaluate(`refreshCodeReviewData(false)`);
  await settle(8);
  assert.equal(modal.querySelector('[data-thread-reply="crt-1"]').value, '正在输入但尚未发送的草稿');

  // Confirm thread for fix
  modal.querySelector('[data-thread-status="crt-1"][data-status="confirmed_fix"]').click();
  await settle(12);
  assert.match(modal.textContent, /已确认 1 项待修改/);

  // Trigger Round #1 modification using Cursor Coder Backend
  chooseOption(modal.querySelector('#crvCoderModelSelect'), 'cursor:claude-4-sonnet');
  modal.querySelector('#crvRunFixBtn').click();
  await settle(12);

  assert.equal(roundCalls.length, 1);
  assert.equal(roundCalls[0].model, 'cursor:claude-4-sonnet');
  assert.equal(roundCalls[0].reviewerModel, 'claude-code:claude-sonnet-4-6');

  // Switch to Round #1 Interdiff
  const roundTab = modal.querySelector('[data-diff-mode="round"][data-round="1"]');
  assert.ok(roundTab, 'Round #1 interdiff tab rendered');
  roundTab.click();
  await settle(12);
  assert.match(modal.textContent, /return "guest"/);

  // Approve and finish review (confirm dialog pops up -> click confirm)
  modal.querySelector('[data-crv-approve]').click();
  await settle(8);
  const confirmBtn = app.document.querySelector('#confirmModal .button.primary, #confirmOk');
  if (confirmBtn) {
    confirmBtn.click();
    await settle(12);
  }
  assert.equal(approvedPayloads.length, 1);
  assert.equal(approvedPayloads[0].nodeId, 'code-review');
  assert.equal(modal.hidden, true);
});
