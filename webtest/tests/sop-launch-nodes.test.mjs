import test from 'node:test';
import assert from 'node:assert/strict';
import {chooseOption, loadApp, settle} from '../lib/load-app.mjs';

const design = ['outline', 'scope', 'architecture', 'design-accept'];
const delivery = ['qa', 'accept', 'delivery'];

test('development preset starts at Spec and preserves the implementation through delivery', async t => {
  const app = await loadApp();
  t.after(app.close);
  const node = (id, launchGroup) => ({id, name: id, launchGroup});
  const common = [node('backend-implement', 'backend'), node('frontend-implement', 'frontend'),
    node('backend-review', 'backend'), node('frontend-review', 'frontend'), ...delivery.map(id => node(id))];
  const workflows = [
    {id: 'development', nodes: [...design.map(id => node(id)), node('development-spec'), node('development-spec-approval'), ...common]},
    {id: 'split-spec', nodes: [...design.map(id => node(id)), node('backend-spec', 'backend'), node('frontend-spec', 'frontend'), ...common]},
    {id: 'quick-development', nodes: [node('plan'), node('implement')]},
  ].map(workflow => ({...workflow, tags: ['selectable-nodes'], status: 'published'}));
  const select = app.document.querySelector('#runWorkflowChoice');
  app.evaluate(`state.data.workflows=${JSON.stringify(workflows)}`);
  select.replaceChildren(...workflows.map(({id}) => new app.window.Option(id, id)));
  const button = label => [...app.document.querySelectorAll('#sopLaunchNodePresets button')]
    .find(item => item.textContent === label);
  const disabled = () => [...app.evaluate('sopLaunchDisabledNodes()')];
  const selectWorkflow = id => {
    select.value = id;
    app.evaluate('renderSOPLaunchNodes()');
  };

  selectWorkflow('development');
  button('仅开发').click();
  assert.deepEqual(disabled(), design);
  assert.match(app.document.querySelector('#sopLaunchNodeSummary').textContent, /9 \/ 13/);
  button('仅前端').click();
  assert.deepEqual(disabled(), ['backend-implement', 'backend-review']);
  button('仅后端').click();
  assert.deepEqual(disabled(), ['frontend-implement', 'frontend-review']);
  button('全部节点').click();
  assert.deepEqual(disabled(), []);

  selectWorkflow('split-spec');
  button('仅开发').click();
  assert.deepEqual(disabled(), design);
  selectWorkflow('quick-development');
  assert.equal(button('仅开发'), undefined);
});

test('manual issue launch shares the source picker and remembers the latest selection in the browser', async t => {
  const app = await loadApp();
  t.after(app.close);
  const {document, router} = app;
  router.get('/api/sop-launch/options', {
    requiresSource: true, defaultRunner: 'mac', localBranchDelivery: true, localSourceGroups: ['backend','frontend'],
    runners: [{id:'mac', name:'My Mac', localBranchDelivery:true, isolatedLocalSources:true}],
    cloud: {error:'Unavailable'}, clis: [],
  });
  const issue = {id:'issue-source', projectId:'project-1', title:'Use the selected source', description:'Default scope', workflowId:'delivery-local', repositoryId:'git-a'};
  app.evaluate(`
    state.projectFilter='project-1';
    state.data.capabilities={personalExecutors:true};
    state.data.issues=[${JSON.stringify(issue)}];
    state.data.tasks=[];
    state.data.workflows=[{id:'delivery-local', projectId:'project-1', name:'Development', status:'published', nodes:[]}];
    state.data.repositories=[
      {id:'git-a', projectId:'project-1', name:'Git A', cloneUrl:'https://example.test/git-a'},
      {id:'git-b', projectId:'project-1', name:'Git B', cloneUrl:'https://example.test/git-b'}
    ];
    openIssueDetail=async()=>{};
    refreshIssues=async()=>{};
    refreshRuns=async()=>{};
    rememberSOPLaunch('project-1','delivery-local',{execution:{mode:'runner',runnerId:'mac',sourcePaths:['/old/backend']}});
    openRunModal('delivery-local');
  `);
  await settle();
  const source = document.querySelector('#sopLaunchSource');
  assert.equal(source.value, 'directory');
  chooseOption(source, 'repo:git-b');
  document.querySelector('#runModal .modal-close').click();
  await app.evaluate("triggerIssue('issue-source')");
  await settle();
  assert.equal(source.value, 'repo:git-b');
  assert.ok([...source.options].some(option => option.value === 'issue'));
  const taskInput = document.querySelector('#runInput');
  assert.equal(taskInput.value, issue.title + '\n\n' + issue.description);
  assert.equal(taskInput.readOnly, false);
  taskInput.value = issue.title + '\n\nReview the desktop flow only.';
  taskInput.dispatchEvent(new app.window.Event('input', {bubbles: true}));
  assert.equal(router.calls.filter(call => call.path.endsWith('/dispatch')).length, 0);

  chooseOption(source, 'directory');
  app.evaluate("$('#sopLaunchPath').value='/next/frontend'; addSOPLaunchDirectory('/next/frontend')");
  const frontend = document.querySelector('select[aria-label=前端目录]');
  assert.equal(frontend.selectedOptions[0].text, 'frontend');
  assert.equal(document.getElementById(frontend.getAttribute('aria-describedby')).textContent, '/next/frontend');
  const openFrontend = () => {
    frontend.dispatchEvent(new app.window.KeyboardEvent('keydown', {key: 'ArrowDown', bubbles: true, cancelable: true}));
    return document.getElementById(frontend.getAttribute('aria-controls'));
  };
  const panel = openFrontend();
  assert.deepEqual([...panel.querySelectorAll('.hui-select-option-description')].map(item => item.textContent),
    ['/old/backend','/next/frontend']);
  panel.querySelectorAll('.hui-select-option')[1].click();
  assert.equal(document.activeElement, frontend);
  assert.match(document.querySelector('#sopLaunchStatus').textContent, /必须使用不同/);
  openFrontend().querySelectorAll('.hui-select-option')[2].click();
  assert.equal(document.getElementById(frontend.getAttribute('aria-describedby')).textContent, '/next/frontend');
  router.post('/api/issues/issue-source/dispatch', ({body}) => {
    assert.equal(body.workflowId, 'delivery-local');
    assert.equal(body.repositoryId, undefined);
    assert.equal(body.input, issue.title + '\n\nReview the desktop flow only.');
    assert.deepEqual(body.execution, {mode:'runner', runnerId:'mac', sourcePaths:['/old/backend','/next/frontend'], sourceGroups:{backend:'/old/backend',frontend:'/next/frontend'}, localBranchDelivery:true});
    return {id:'task-1', issueId:issue.id};
  });
  await app.evaluate('startRun()');
  assert.equal(router.calls.filter(call => call.path.endsWith('/dispatch')).length, 1);
  assert.equal(document.querySelector('#runModal').classList.contains('open'), false);
  app.evaluate("openRunModal('delivery-local')");
  await settle();
  assert.equal(source.value, 'directory');
  assert.deepEqual([...app.evaluate('sopLaunchSelectedPaths()')], ['/old/backend','/next/frontend']);
  assert.equal(document.querySelector('[aria-label=前端目录]').value, '/next/frontend');
});

test('document approvals use the workspace despite old local document capability flags', async t => {
  const app = await loadApp();
  t.after(app.close);
  const id = 'local-sop-development';
  app.router.get('/api/sop-launch/options', {
    requiresSource: false, defaultRunner: 'mac', localSopDocuments: true,
    runners: [{id:'mac', name:'Mac', localSopDocuments:true}],
    cloud: {id:'cloud', name:'Cloud'}, clis: [],
  });
  app.evaluate(`
    state.projectFilter='project-1';
    state.data.capabilities={personalExecutors:true};
    state.data.workflows=[{
      id:'${id}', projectId:'project-1', name:'需求开发', status:'published',
      nodes:[{id:'outline',type:'agent'},{id:'scope',type:'approval'}],
    }];
    openRunModal('${id}');
  `);
  await settle();
  const field=app.document.querySelector('#sopLaunchRequirementField');
  assert.equal(field,null);
  const local=app.evaluate('JSON.stringify(sopLaunchSelection([]))');
  assert.deepEqual(JSON.parse(local),{execution:{mode:'runner',runnerId:'mac'}});
  chooseOption(app.document.querySelector('#sopLaunchEnvironment'),'cloud');
  const cloud=app.evaluate('JSON.stringify(sopLaunchSelection([]))');
  assert.deepEqual(JSON.parse(cloud),{execution:{mode:'cloud'}});
});
