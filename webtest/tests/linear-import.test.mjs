import test from 'node:test';
import assert from 'node:assert/strict';
import { chooseOption, loadApp, settle } from '../lib/load-app.mjs';

test('Linear authorization previews issues without a project and imports the picked issue', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const { document, router, window } = app;
  router.get('/api/sync/linear/mcp', { enabled: true, connected: true });
  router.post('/api/sync/linear/projects', { projects: [] });
  const unassigned = { id: 'uuid-1', identifier: 'ENG-1', title: 'Unassigned request' };
  const mine = { id: 'uuid-2', identifier: 'ENG-2', title: 'My request' };
  let finishUnassigned;
  const pendingUnassigned = new Promise((resolve) => { finishUnassigned = resolve; });
  router.post('/api/sync/linear/preview', ({ body }) => {
    assert.equal(body.linearProjectId, '');
    if (body.filter.assignee === 'null') return pendingUnassigned;
    return { issues: body.filter.assignee === 'me' ? [mine] : [unassigned, mine] };
  });
  router.post('/api/sync/linear/import', ({ body }) => {
    assert.equal(body.filter.assignee, 'me');
    assert.deepEqual(body.issueIds, [mine.id]);
    return { created: 1, updated: 0, unchanged: 0 };
  });
  app.evaluate("state.projectFilter='project-1'");
  const dialog = document.querySelector('#linearImportDialog');
  dialog.dispatchEvent(new window.CustomEvent('linear-oauth-return', { detail: 'connected' }));
  await settle();

  const preview = document.querySelector('#linearImportPreview');
  const submit = document.querySelector('#linearSubmitImport');
  assert.match(preview.textContent, /Unassigned request/);
  assert.equal(submit.disabled, true);
  preview.querySelector('input').click();
  assert.equal(submit.disabled, false);

  const assignee = document.querySelector('#linearImportAssignee');
  chooseOption(assignee, 'null');
  assert.equal(submit.disabled, true);
  const supersededRequest = router.calls.at(-1);
  assert.equal(supersededRequest.path, '/api/sync/linear/preview');
  assert.equal(supersededRequest.body.filter.assignee, 'null');
  chooseOption(assignee, 'me');
  assert.equal(supersededRequest.options.signal.aborted, true);
  await settle();
  assert.match(preview.textContent, /My request/);
  finishUnassigned({ issues: [unassigned] });
  await settle();
  assert.equal(preview.querySelectorAll('li').length, 1);
  assert.match(preview.textContent, /My request/);
  preview.querySelector('input').click();
  submit.click();
  await settle();
  assert.equal(dialog.open, false);
  assert.equal(router.calls.filter((call) => call.path === '/api/sync/linear/import').length, 1);
});
