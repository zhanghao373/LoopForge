import {test,expect,watchErrors} from './fixtures.mjs';
import {get,cleanup,waitRun} from '../lib/api.mjs';
import {createWorkflow,script,approval,startRun} from '../lib/fixtures.mjs';

test.afterAll(cleanup);

test('bundled IDE: open a real workspace, load its file and render the editor',async({page})=>{
  const wf=await createWorkflow('ui-ide',[script('seed',"printf 'browser editor acceptance\\n' > note.txt"),approval('gate','seed')]);
  const {id}=await startRun(wf);
  await waitRun(id,r=>r.nodes?.gate?.status==='waiting_approval');
  const errors=watchErrors(page);
  await page.goto(`/vscode.html?run=${encodeURIComponent(id)}`);
  await expect(page.locator('.monaco-workbench')).toBeVisible({timeout:60_000});
  await expect(page.getByText('note.txt',{exact:true}).first()).toBeVisible({timeout:30_000});
  await page.getByText('note.txt',{exact:true}).first().dblclick();
  await expect(page.locator('.monaco-editor .view-lines')).toContainText('browser editor acceptance',{timeout:30_000});
  expect((await get(`/api/runs/${id}/workspace/file?path=note.txt`)).content).toBe('browser editor acceptance\n');
  expect(errors).toEqual([]);
});

test('bundled IDE: render Markdown beside its source', async ({ page }) => {
  const seed = [
    "cat > spec.md <<'EOF'",
    '# Workspace spec',
    '',
    '| Name | Status |',
    '| --- | --- |',
    '| Preview | Ready |',
    '',
    '[Related spec](./related.md)',
    '',
    '![Workspace image](./diagram.svg)',
    '',
    '<strong id="raw-preview-html">Raw HTML</strong>',
    'EOF',
    "printf '# Related spec\\n' > related.md",
    `printf '%s' '<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10"/></svg>' > diagram.svg`
  ].join('\n');
  const workflow = await createWorkflow('ui-ide-markdown', [script('seed', seed), approval('gate', 'seed')]);
  const { id } = await startRun(workflow);
  await waitRun(id, run => run.nodes?.gate?.status === 'waiting_approval');

  await page.goto(`/vscode.html?run=${encodeURIComponent(id)}`);
  await page.getByText('spec.md', { exact: true }).first().dblclick({ timeout: 30_000 });
  await page.getByRole('button', { name: /Open Preview to the Side/ }).click();
  const preview = page.frameLocator('iframe.webview').frameLocator('iframe#active-frame');
  await expect(preview.getByRole('heading', { name: 'Workspace spec' })).toBeVisible({ timeout: 30_000 });
  await expect(preview.getByRole('cell', { name: 'Ready' })).toBeVisible();
  await expect(preview.getByRole('img', { name: 'Workspace image' })).toHaveJSProperty('naturalWidth', 10);
  await expect(preview.locator('.markdown-body')).toContainText('<strong id="raw-preview-html">Raw HTML</strong>');
  await expect(preview.locator('#raw-preview-html')).toHaveCount(0);
  await expect(page.locator('.monaco-editor .view-lines')).toContainText('Workspace spec');
  await preview.getByRole('link', { name: 'Related spec' }).click();
  await expect(preview.getByRole('heading', { name: 'Related spec' })).toBeVisible();
});

test('bundled IDE: browse files when startup fails, then retry the editor',async({page})=>{
  const wf=await createWorkflow('ui-ide-fallback',[script('seed',"printf 'workspace fallback acceptance\\n' > note.txt"),approval('gate','seed')]);
  const {id}=await startRun(wf);
  await waitRun(id,r=>r.nodes?.gate?.status==='waiting_approval');
  await page.addInitScript(()=>localStorage.setItem('loopforge.lang','en'));
  await page.route('**/workbench.web.main.css',route=>route.abort(),{times:1});
  await page.goto(`/vscode.html?run=${encodeURIComponent(id)}`);
  await expect(page.getByText('Could not start VS Code',{exact:true})).toBeVisible();
  await page.getByRole('button',{name:'Browse files read-only'}).click();
  await page.getByRole('button',{name:'note.txt'}).click();
  await expect(page.getByText('workspace fallback acceptance',{exact:true})).toBeVisible();
  await page.getByRole('button',{name:'Retry IDE'}).click();
  await expect(page.getByText('note.txt',{exact:true}).first()).toBeVisible({timeout:60_000});
});
