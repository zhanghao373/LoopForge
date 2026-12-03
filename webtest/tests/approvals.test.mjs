import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, settle } from '../lib/load-app.mjs';

test('approval helpers explain gates, failures, pauses, and contextual payloads', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const result = app.evaluate(`
    (() => {
      const run={id:'approval-run',status:'waiting',workflowId:'flow-1',pauseRequested:false,
        workflowSnapshot:{id:'flow-1',name:'交付 SOP',version:1,revision:1,nodes:[
          {id:'build',name:'构建',type:'script'},
          {id:'review',name:'人工验收',type:'approval',rejectTo:'build',taskPrompt:'检查测试结果'},
          {id:'ship',name:'发布',type:'agent'}],
          edges:[{source:'build',target:'review'},{source:'review',target:'ship'}]},
        nodes:{review:{status:'waiting_approval',gateResult:{decision:'human',actionRequired:'检查截图',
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
  assert.match(result.recovery, /手动通过，继续下游/);
  assert.match(result.agentRecovery, /补充信息，重跑当前节点/);
  assert.match(result.agentRecovery, /去配置 CodeBuddy API Key/);
  assert.match(result.callout, /等待人工确认/);
  assert.match(result.retryPanel, /重试失败节点/);
  assert.equal(JSON.stringify(result.pausedNodes), JSON.stringify(['review']));
});

test('approval list sends context and removes the approved run after refreshing', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'approval-run', projectId: 'project-1', status: 'waiting', workflowId: 'flow-approval', createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 SOP', version: 1, revision: 1,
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
  assert.match(card.textContent, /交付 SOP/);
  assert.match(card.textContent, /为什么需要人工确认/);
  card.querySelector('[data-human-context]').value = '验收通过，保留截图';
  card.querySelector('[data-approve]').click();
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
