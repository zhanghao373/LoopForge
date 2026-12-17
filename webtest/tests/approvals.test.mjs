import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, settle } from '../lib/load-app.mjs';

test('approval helpers explain gates, failures, pauses, and contextual payloads', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const result = app.evaluate(`
    (() => {
      const run={id:'approval-run',status:'waiting',workflowId:'flow-1',pauseRequested:false,
        workflowSnapshot:{id:'flow-1',name:'交付 LOOP',version:1,revision:1,nodes:[
          {id:'build',name:'构建',type:'script'},
          {id:'review',name:'人工验收',type:'approval',rejectTo:'build',taskPrompt:'检查测试结果'},
          {id:'ship',name:'发布',type:'agent'}],
          edges:[{source:'build',target:'review'},{source:'review',target:'ship'}]},
        nodes:{build:{status:'succeeded'},review:{status:'waiting_approval',gateResult:{decision:'human',actionRequired:'检查截图',
          reason:'视觉差异',summary:'需要确认',findings:[{title:'按钮颜色',evidence:'截图 1'}]}}}};
      state.data.runs=[run];state.activeRun=run;
      return {
        waiting:waitingNodeId(run),
        reason:approvalWaitReason(run,'review'),
        sections:humanGateSectionsHTML(run.nodes.review,run,run.workflowSnapshot.nodes[1]),
        buttons:waitingActionButtons(run.id,'review',run.nodes.review,run.workflowSnapshot.nodes[1],run.workflowSnapshot.nodes),
        context:withHumanContext({nodeId:'review',reason:'人工确认',context:'请保留日志'}),
        paused:pausedRunPanelHTML({...run,pauseRequested:true,nodes:{review:{status:'waiting_approval',activity:'用户暂停'}}}),
        recovery:failedNodeRecoveryCalloutHTML(run.id,{id:'build',name:'构建',type:'script'},{error:'exit 1'}),
        agentRecovery:failedNodeRecoveryCalloutHTML(run.id,{id:'ship',name:'发布',type:'agent'},
          {error:'CodeBuddy API Key invalid',gateResult:{decision:'pass',summary:'已实现',findings:[{title:'校验',evidence:'失败'}]}}),
        callout:approvalCalloutHTML(run.workflowSnapshot.nodes[1],run.nodes.review,run.workflowSnapshot.nodes),
        retryPanel:failedResumePanelHTML({...run,status:'failed',nodes:{build:{status:'failed'}},
          workflowSnapshot:{...run.workflowSnapshot,nodes:[{id:'build',name:'构建',type:'script'}]}}),
        pausedNodes:pausedWorkflowNodes({...run,pauseRequested:true,nodes:{review:{status:'waiting_approval',activity:'用户暂停'}}}).map(n=>n.id),
        refresh:refreshRunSOPButtonHTML({...run,status:'waiting'})
      };
    })()
  `);
  assert.equal(result.waiting, 'review');
  assert.match(result.reason, /「构建」已完成/);
  assert.match(result.reason, /确认后继续「发布」/);
  assert.match(result.sections, /检查截图|视觉差异|按钮颜色|截图 1/);
  assert.match(result.buttons, /退回上游「构建」/);
  assert.match(result.context.reason, /人工补充上下文/);
  assert.match(result.paused, /运行已暂停/);
  assert.doesNotMatch(result.recovery, /data-pass-node|data-approve/);
  assert.match(result.recovery, /重试当前节点/);
  assert.match(result.agentRecovery, /重试当前节点/);
  assert.match(result.agentRecovery, /去配置 CodeBuddy API Key/);
  assert.match(result.callout, /等待人工确认/);
  assert.match(result.retryPanel, /重试失败节点/);
  assert.equal(JSON.stringify(result.pausedNodes), JSON.stringify(['review']));
});

test('paused scripts can only be skipped from advanced recovery and still require a usable route', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'paused-script', status: 'waiting', pauseRequested: true,
    workflowSnapshot: {
      nodes: [{id:'route', name:'Route', type:'script'}, {id:'next', name:'Next', type:'script'}],
      edges: [{source:'route', target:'next', condition:{type:'route', values:['next']}}],
    },
    nodes: {route:{status:'waiting_approval', activity:'用户暂停'}},
  };
  for (const [edges, canPass] of [[run.workflowSnapshot.edges, false], [[], true]]) {
    const paused = {...run, workflowSnapshot:{...run.workflowSnapshot, edges}};
    const panel = app.document.createElement('div');
    panel.innerHTML = app.evaluate(`pausedRunPanelHTML(${JSON.stringify(paused)})`);
    assert.ok(panel.querySelector('[data-resume-paused]'));
    assert.equal(panel.querySelector('[data-pass-node]'), null);
    panel.innerHTML = app.evaluate(`pausedRunPanelHTML(${JSON.stringify(paused)},{advanced:true})`);
    const advanced = panel.querySelector('.run-advanced-recovery');
    assert.equal(Boolean(advanced?.querySelector('[data-pass-node]')), canPass);
    if (advanced) assert.equal(advanced.open, false);
  }
});

test('technical waits are not approvable and show diagnostics with the correct recovery path', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'run-technical', status:'waiting', workflowId:'flow-1',
    workflowSnapshot:{ id:'flow-1', nodes:[{id:'review',type:'agent',name:'评审节点'}] },
    nodes:{review:{nodeId:'review',status:'waiting_approval',error:'未收到 submit_gate_result，恢复 CLI session 后仍未提交'}},
  };
  app.evaluate(`state.data.runs=[${JSON.stringify(run)}];state.activeRun=state.data.runs[0]`);
  const output = app.document.createElement('div');
  output.innerHTML = app.evaluate(`humanDecisionPanelHTML('run-technical','review',state.activeRun.nodes.review,
    state.activeRun.workflowSnapshot.nodes[0],state.activeRun.workflowSnapshot.nodes,state.activeRun)`);
  assert.match(output.querySelector('.callout-content').textContent, /退出前没有提交可验证的节点结果/);
  assert.doesNotMatch(output.querySelector('.callout-content').textContent, /submit_gate_result/);
  assert.match(output.querySelector('details pre').textContent, /submit_gate_result/);
  assert.equal(output.querySelector('[data-approve]'), null);
  assert.ok(output.querySelector('[data-retry-node="run-technical"]'));
  assert.equal(app.evaluate('approvalSelectable(state.activeRun)'), false);
  await app.evaluate(`approveRun('run-technical','review')`);
  assert.equal(app.router.calls.some(c=>c.path==='/api/runs/run-technical/approve'), false);

  app.evaluate(`Object.assign(state.activeRun.nodes.review,{recoveryState:'retry_decision_required',error:'Worker stopped'});`);
  output.innerHTML = app.evaluate(`humanDecisionPanelHTML('run-technical','review',state.activeRun.nodes.review,
    state.activeRun.workflowSnapshot.nodes[0],state.activeRun.workflowSnapshot.nodes,state.activeRun)`);
  assert.ok(output.querySelector('[data-decline-retry]'));
  assert.equal(output.querySelector('[data-approve]'), null);
  await app.evaluate(`approveRun('run-technical','review')`);
  assert.equal(app.router.calls.some(c=>c.path==='/api/runs/run-technical/approve'), false);

  app.evaluate(`Object.assign(state.activeRun.nodes.review,{recoveryState:'none',error:'Please confirm even if the notes mention max turns'});`);
  assert.equal(app.evaluate('approvalSelectable(state.activeRun)'), true);

  app.evaluate(`state.activeRun.status='failed';state.activeRun.nodes.review={
    nodeId:'review',status:'failed',error:'repository example: origin differs from the frozen clone URL'}`);
  output.innerHTML = app.evaluate('failedResumePanelHTML(state.activeRun)');
  assert.match(output.querySelector('.callout-content').textContent,/原运行重试.*沿用发起时保存的仓库/);
  assert.ok(output.querySelector('[data-run-recovery-new].primary'));
  assert.ok(output.querySelector('[data-retry-node].ghost'));
  assert.match(output.querySelector('details pre').textContent,/origin differs from the frozen clone URL/);
});

test('approval list sends context and removes the approved run after refreshing', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'approval-run', projectId: 'project-1', status: 'waiting', workflowId: 'flow-approval', createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 LOOP', version: 1, revision: 1,
      nodes: [{ id: 'review', name: '验收', type: 'approval', taskPrompt: '确认结果' }], edges: [],
    },
    nodes: { review: { status: 'waiting_approval' } },
  };
  app.router.get('/api/runs/approval-run', run);
  app.router.post('/api/runs/approval-run/approve', { ok: true });
  app.router.get('/api/runs', [{ ...run, status: 'running' }]);
  app.router.get('/api/tasks', []);
  app.router.get('/api/issues', []);
  app.router.post('/api/runs/approval-run/retry', { ...run, status: 'running' });
  app.router.post('/api/runs/approval-run/resume', { ...run, status: 'running' });
  app.router.post('/api/runs/approval-run/pause', { ok: true });
  app.evaluate(`
    state.currentUser={id:7,loginName:'reviewer'};
    state.data.runs=${JSON.stringify([run])};
    state.data.tasks=[];state.data.issues=[];
  `);
  await app.evaluate(`renderApprovals(true)`);
  const card = app.document.querySelector('#approvalList .ap-card');
  assert.match(card.textContent, /交付 LOOP/);
  assert.match(card.textContent, /为什么需要人工确认/);
  const draft = card.querySelector('[data-human-context]');
  draft.value = '验收通过，保留截图';
  draft.focus();
  draft.setSelectionRange(2, 4, 'forward');

  await app.evaluate('renderApprovals(true)');
  const refreshed = app.document.querySelector('#approvalList .ap-card');
  const refreshedDraft = refreshed.querySelector('[data-human-context]');
  assert.equal(refreshedDraft.value, '验收通过，保留截图');
  assert.equal(app.document.activeElement, refreshedDraft);
  assert.equal(refreshedDraft.selectionStart, 2);
  assert.equal(refreshedDraft.selectionEnd, 4);
  refreshed.querySelector('[data-approve]').click();
  await settle(6);
  const call = app.router.calls.find(c => c.path === '/api/runs/approval-run/approve');
  assert.equal(call.method, 'POST');
  assert.equal(call.body.context, '验收通过，保留截图');
  assert.equal(app.document.querySelector('#approvalList .ap-card'), null);
  assert.match(app.document.querySelector('#approvalList').textContent, /没有需要你拍板的需求/);

  app.evaluate(`
    state.data.runs=[${JSON.stringify(run)}];
    state.activeRun=state.data.runs[0];
    const root=document.createElement('div');root.className='human-decision';
    root.innerHTML='<textarea data-human-context>补充测试日志</textarea><button id="retry-source"></button>';
    document.body.append(root);
  `);
  await app.evaluate(`retryWaitingNode('approval-run','review',document.querySelector('#retry-source'))`);
  assert.equal(app.router.calls.find(c => c.path === '/api/runs/approval-run/retry').body.context, '补充测试日志');
  await app.evaluate(`resumePausedRun('approval-run',document.querySelector('#retry-source'))`);
  assert.equal(app.router.calls.find(c => c.path === '/api/runs/approval-run/resume').body.context, '补充测试日志');
  const patched = app.evaluate(`patchCachedRun('approval-run',{pauseRequested:true});state.activeRun.pauseRequested`);
  assert.equal(patched, true);
  app.evaluate(`window.__pauseRun=pauseRun('approval-run')`);
  await settle(2);
  app.document.querySelector('#confirmOkBtn').click();
  await app.evaluate(`window.__pauseRun`);
  assert.ok(app.router.calls.some(c => c.method === 'POST' && c.path === '/api/runs/approval-run/pause'));
});

test('QA rework confirmation sends the recorded proposal instead of approving the gate', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const result = await app.evaluate(`(async()=>{
    const qa={id:'qa',type:'agent',reworkTargets:['backend','frontend']};
    const nodes=[{id:'backend',name:'后端开发'},{id:'frontend',name:'前端开发'},qa];
    const waiting={status:'waiting_approval',attempt:2,reworkCount:0,gateResult:{decision:'rework',reworkTargets:['backend','frontend']}};
    const run={id:'qa-run',status:'waiting',nodes:{qa:waiting},workflowSnapshot:{nodes}};
    state.activeRun=run;
    const root=document.createElement('div');
    root.innerHTML=approvalCalloutHTML(qa,waiting,nodes,run.id);
    root.querySelector('[data-human-context]').value='保留回归报告';
    let request;
    runAction=async (...args)=>{request=args};
    bindSuggestedReworkActions(root);
    await root.querySelector('[data-confirm-rework]').onclick();
    return {request,canBatchApprove:approvalSelectable(run),html:root.innerHTML};
  })()`);
  assert.match(result.html, /后端开发、前端开发/);
  assert.doesNotMatch(result.html, /data-approve/);
  assert.equal(result.canBatchApprove, false);
  const [id, action, payload] = JSON.parse(JSON.stringify(result.request));
  assert.equal(id, 'qa-run');
  assert.equal(action, 'reject');
  assert.deepEqual(payload, {
    nodeId: 'qa', useSuggestedTargets: true, context: '保留回归报告',
    expected: { status: 'waiting_approval', attempt: 2, reworkCount: 0 },
  });
});

test('approval card counts only time spent waiting in the current attempt', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  app.evaluate(`
    Date.now=()=>Date.parse('2026-11-27T05:00:30Z');
    state.currentView='approvals';
    window.__waitRun={id:'wait-run',status:'waiting',workflowId:'spec',createdAt:'2026-11-27T03:00:00Z',
      workflowSnapshot:{nodes:[{id:'review',name:'人工审核开发 Spec',type:'approval'}],edges:[]},
      nodes:{review:{status:'waiting_approval',attempt:3,startedAt:'2026-11-27T04:55:00Z',finishedAt:'2026-11-27T05:00:00Z'}},
      events:[{type:'gate.waiting',nodeId:'review',timestamp:'2026-11-27T04:00:00Z'}]};
    document.querySelector('#approvalList').innerHTML=approvalCardHTML(window.__waitRun);
  `);
  const card = app.document.querySelector('#approvalList .ap-card');
  const clock = card.querySelector('time');
  assert.equal(clock.dateTime, '2026-11-27T05:00:00.000Z');
  assert.equal(clock.textContent, '已等待 不到 1 分钟');
  const input = card.querySelector('[data-human-context]');
  input.value = '正在补充审核意见';
  app.evaluate(`Date.now=()=>Date.parse('2026-11-27T05:03:00Z');updateApprovalWaitTimes()`);
  assert.equal(clock.textContent, '已等待 3 分钟');
  assert.equal(input.value, '正在补充审核意见');

  const withoutFinishedAt = app.evaluate(`
    delete window.__waitRun.nodes.review.finishedAt;
    approvalWaitHTML(window.__waitRun,'review')
  `);
  assert.equal(withoutFinishedAt, '');
  const withCurrentEvent = app.evaluate(`
    window.__waitRun.events.push({type:'gate.waiting',nodeId:'review',timestamp:'2026-11-27T05:02:00Z'});
    approvalWaitHTML(window.__waitRun,'review')
  `);
  assert.match(withCurrentEvent, /已等待 1 分钟/);
  const paused = app.evaluate(`
    window.__waitRun.pauseRequested=true;
    window.__waitRun.events.push({type:'run.paused',timestamp:'2026-11-27T05:03:00Z'});
    approvalWaitHTML(window.__waitRun,'review')
  `);
  assert.match(paused, /已暂停 不到 1 分钟/);
});

test('AI interaction opens the review session and returns to the updated approval card', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'run-review', status: 'waiting', workflowId: 'spec', workspaceCleanedAt: '0001-01-01T00:00:00Z',
    executionContext: { projectId: 'project-1', responsibleUserId: 7 },
    workflowSnapshot: {
      nodes: [{ id: 'spec', name: '开发 Spec', type: 'agent' }, { id: 'review', name: '人工审核', type: 'approval' }],
      edges: [{ source: 'spec', target: 'review' }],
    },
    nodes: { spec: { status: 'succeeded', attempt: 3 }, review: { status: 'waiting_approval', attempt: 3, reworkCount: 2 } },
    artifacts: [{ id: 'contract-3', nodeId: 'spec', name: 'contract', path: 'interface-contract.md', attempt: 3, mediaType: 'text/markdown' }],
  };
  const sessionId = 'sop-review-example';
  const path = 'interface-contract.md';
  const reviewed = { ...run, nodes: { ...run.nodes, review: { ...run.nodes.review, approvalReview: { sessionId, files: [{ artifactId: 'contract-3', path }] } } } };
  app.router.get('/api/runs/run-review', run);
  app.router.get('/api/runs', [run]);
  app.router.get('/api/tasks', []);
  app.router.get('/api/issues', []);
  app.router.post('/api/runs/run-review/review-conversation', { sessionId });
  app.router.get('/api/runs/run-review/workspace/review-artifact', { path, content: '# Revised contract', sha256: 'workspace-tag', size: 18 });
  app.evaluate(`state.currentUser={id:7};state.data.runs=[${JSON.stringify(run)}];state.data.tasks=[];state.data.issues=[];state.currentView='approvals';`);
  await app.evaluate('renderApprovals(true)');
  app.document.querySelector('[data-ap-review-node]').click();
  await settle(5);
  assert.match(app.document.querySelector('#artifactPreview').textContent, /工作区产物/);
  app.evaluate('closeArtifactPreview()');
  const button = app.document.querySelector('[data-ap-chat]');
  assert.equal(button?.textContent, 'AI 交互');
  button.click();
  await settle(5);
  const call = app.router.calls.find(c => c.path.endsWith('/review-conversation'));
  assert.deepEqual(call?.body, { nodeId: 'review', expected: { status: 'waiting_approval', attempt: 3, reworkCount: 2 } });
  const frame = app.document.querySelector('#chatNextFrame');
  assert.match(frame.getAttribute('src'), /session=sop-review-example/);

  app.router.get('/api/runs/run-review', reviewed);
  app.router.get('/api/runs', [reviewed]);
  app.evaluate(`window.dispatchEvent(new MessageEvent('message',{origin:location.origin,source:document.querySelector('#chatNextFrame').contentWindow,
    data:{type:'agentflow-return-to-approval',sessionId:${JSON.stringify(sessionId)},runId:'run-review',nodeId:'review'}}));`);
  await settle(5);
  assert.equal(app.evaluate('activeViewName()'), 'approvals');
  app.document.querySelector('[data-ap-review-node]').click();
  await settle(5);
  assert.match(app.document.querySelector('#artifactPreview').textContent, /Revised contract/);
});

test('Unified Attention Center aggregates chat native approvals, failed runs, unread receipts, and ambient running bar', async (t) => {
  const app = await loadApp();
  t.after(app.close);

  app.router.get('/api/assistant/sessions', [
    { id: 'sess-running', title: '重构订单服务', executor: 'codex', generationStatus: 'running', unread: false },
    { id: 'sess-unread', title: 'Antigravity 架构审查', executor: 'agy', generationStatus: 'completed', unread: true },
    { id: 'sess-failed', title: 'Cursor 修复并发锁', executor: 'cursor', generationStatus: 'failed', unread: false },
  ]);
  app.router.get('/api/assistant/sessions/sess-running/native-approvals', [
    { id: 'na-1', actorId: 7, summary: '推送分支到远端', input: { command: 'git push origin loopforge/chat-123' } },
  ]);
  app.router.post('/api/assistant/sessions/sess-running/native-approvals/na-1', { decision: 'allow' });
  app.router.post('/api/assistant/sessions/sess-unread/read', { ok: true });

  const failedRun = {
    id: 'run-failed-1', status: 'failed', workflowId: 'flow-1',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: { id: 'flow-1', name: '后端交付 SOP', nodes: [{ id: 'test', name: '单测校验', type: 'script' }] },
    nodes: { test: { status: 'failed', error: 'go test failed: exit 1' } },
  };
  const runningSOP = {
    id: 'run-live-1', status: 'running', workflowId: 'flow-2',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: { id: 'flow-2', name: '前端巡检 SOP', nodes: [] },
    nodes: {},
  };

  app.evaluate(`
    state.currentUser={id:7,loginName:'dev'};
    state.data.runs=${JSON.stringify([failedRun, runningSOP])};
    state.data.tasks=[];state.data.issues=[];
    state.currentView='approvals';
  `);
  await app.evaluate('renderApprovals(true)');

  const ambient = app.document.querySelector('#attentionAmbientBar');
  assert.equal(ambient.hidden, false);
  assert.match(ambient.textContent, /正在后台运行/);
  assert.match(ambient.textContent, /对话 ×1 · SOP ×1/);

  const filterBar = app.document.querySelector('#attentionFilterBar');
  assert.equal(filterBar.hidden, false);
  assert.match(filterBar.textContent, /全部待处理 \(4\)/);
  assert.match(filterBar.textContent, /待拍板 \(1\)/);
  assert.match(filterBar.textContent, /异常需介入 \(2\)/);
  assert.match(filterBar.textContent, /完成回执 \(1\)/);

  const badge = app.document.querySelector('#approvalNavBadge');
  assert.equal(badge.hidden, false);
  assert.equal(badge.textContent, '4');

  // Inline approve chat external command
  app.router.get('/api/assistant/sessions/sess-running/native-approvals', []);
  app.document.querySelector('[data-at-decide-native="allow"]').click();
  await settle(6);
  const nativeCall = app.router.calls.find(c => c.path === '/api/assistant/sessions/sess-running/native-approvals/na-1' && c.method === 'POST');
  assert.deepEqual(nativeCall?.body, { decision: 'allow' });

  // Filter to receipts and mark unread conversation read
  app.document.querySelector('[data-at-filter="receipts"]').click();
  await settle(4);
  assert.equal(app.document.querySelectorAll('#approvalList .ap-card').length, 1);
  assert.match(app.document.querySelector('#approvalList').textContent, /Antigravity 架构审查/);

  app.router.get('/api/assistant/sessions', [
    { id: 'sess-running', title: '重构订单服务', executor: 'codex', generationStatus: 'running', unread: false },
    { id: 'sess-unread', title: 'Antigravity 架构审查', executor: 'agy', generationStatus: 'completed', unread: false },
    { id: 'sess-failed', title: 'Cursor 修复并发锁', executor: 'cursor', generationStatus: 'failed', unread: false },
  ]);
  app.document.querySelector('[data-at-mark-read="sess-unread"]').click();
  await settle(6);
  assert.ok(app.router.calls.some(c => c.path === '/api/assistant/sessions/sess-unread/read' && c.method === 'POST'));
});

test('skip reasons keep route labels verbatim while naming upstream nodes', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const texts = app.evaluate(`
    (() => {
      const wf={nodes:[{id:'classify',name:'Classify'},{id:'small',name:'Small branch'},{id:'large',name:'Large branch'},
        {id:'classification',name:'Another node'},{id:'size',name:'Size node'}]};
      const numeric={nodes:[{id:'0',name:'零点节点'},{id:'small',name:'Small branch'}]};
      const punctuation={nodes:[...numeric.nodes,{id:'build；check',name:'Build Check'}]};
      const nestedGraph={nodes:[{id:'a',name:'First'},{id:'b',name:'Second'},{id:'a 已跳过（b',name:'Unrelated'}],
        edges:[{source:'a',target:'join'},{source:'b',target:'a'}]};
      const joinedReason='a 已跳过；b 已跳过';
      const ambiguousRoute='a 路由 [small] 未选择此分支；b 路由 [large] 未选择此分支';
      const joinedGraph={nodes:[...nestedGraph.nodes,{id:'a 已跳过；b',name:'Combined'}],
        edges:[{source:'a',target:'join'},{source:'b',target:'join'},{source:'a 已跳过；b',target:'join'}]};
      const quotedArtifact='a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支';
      const quotedGraph={nodes:[...joinedGraph.nodes,{id:'c',name:'Third'}],
        edges:['a','b','c'].map(source=>({source,target:'join'}))};
      const join={id:'join',name:'Join'};
      return {
        route: skipReasonText({skipReason:'classify 路由 [small] 未选择此分支'},wf,{name:'Large branch'}),
        artifact: skipReasonText({skipReason:'classify 的产物 classification 字段 /size 未匹配条件 "small"'},wf,{name:'Large branch'}),
        plain: skipReasonText({skipReason:'classify 已跳过'},wf,{name:'Large branch'}),
        nested: skipReasonText({skipReason:'small 已跳过（classify 的产物 classification 字段 /size 未匹配条件 "small；large"）；large 已命中其他条件，未选择默认分支'},wf,{name:'Join'}),
        numeric: skipReasonText({skipReason:'0 路由 [small] 未选择此分支'},numeric,{name:'Small branch'}),
        graphNested: skipReasonText({skipReason:'a 已跳过（b 路由 [small] 未选择此分支）'},nestedGraph,join),
        ambiguousJoin: skipReasonText({skipReason:joinedReason},joinedGraph,join),
        ambiguousRoute: skipReasonText({skipReason:ambiguousRoute},joinedGraph,join),
        ambiguousQuotedArtifact: skipReasonText({skipReason:quotedArtifact},quotedGraph,join),
        overlappingMarkers: skipReasonText({skipReason:quotedArtifact.replace('x 未匹配条件 true','x 未匹配条件 未匹配条件 true')},quotedGraph,join),
        uniqueJoin: skipReasonText({skipReason:joinedReason},{...joinedGraph,edges:joinedGraph.edges.slice(0,2)},join),
        uniqueNested: skipReasonText({skipReason:'a 已跳过（b 路由 [small] 未选择此分支）'},
          {...nestedGraph,edges:[...nestedGraph.edges,{source:'a 已跳过（b',target:'join'}]},join),
        punctuationId: skipReasonText({skipReason:'build；check 已跳过'},punctuation,{name:'Join'}),
        punctuationPointer: skipReasonText({skipReason:'build；check 的产物 classification 字段 /field；0 已跳过 未匹配条件 true；0 已跳过'},punctuation,{name:'Join'}),
      };
    })()
  `);
  // The upstream node keeps its display name; the reported route label does not.
  assert.equal(texts.route, '上游Classify 路由 [small] 未选择此分支，因此跳过 Large branch');
  assert.equal(texts.artifact, '上游Classify 的产物 classification 字段 /size 未匹配条件 "small"，因此跳过 Large branch');
  assert.equal(texts.plain, '上游Classify 已跳过，因此跳过 Large branch');
  assert.equal(texts.nested, '上游Small branch 已跳过（Classify 的产物 classification 字段 /size 未匹配条件 "small；large"）；Large branch 已命中其他条件，未选择默认分支，因此跳过 Join');
  // A numeric node id must not corrupt the protected route label.
  assert.equal(texts.numeric, '上游零点节点 路由 [small] 未选择此分支，因此跳过 Small branch');
  assert.equal(texts.graphNested, '上游First 已跳过（Second 路由 [small] 未选择此分支），因此跳过 Join');
  assert.equal(texts.ambiguousJoin, 'a 已跳过；b 已跳过');
  assert.equal(texts.ambiguousRoute, 'a 路由 [small] 未选择此分支；b 路由 [large] 未选择此分支');
  assert.equal(texts.ambiguousQuotedArtifact, 'a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支');
  assert.equal(texts.overlappingMarkers, 'a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支');
  assert.equal(texts.uniqueJoin, '上游First 已跳过；Second 已跳过，因此跳过 Join');
  assert.equal(texts.uniqueNested, texts.graphNested);
  assert.equal(texts.punctuationId, '上游Build Check 已跳过，因此跳过 Join');
  assert.equal(texts.punctuationPointer, '上游Build Check 的产物 classification 字段 /field；0 已跳过 未匹配条件 true；零点节点 已跳过，因此跳过 Join');
});
