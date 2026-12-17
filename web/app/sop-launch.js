let launchOptions=null;
let launchProjectID='';
let launchRevision=0;
let launchDirectoryRevision=0;
let launchDirectory=null;
let launchSourceRunner=null;
let launchPaths=[];
let launchSourceGroups={};
let launchIssue=null;

function sopLaunchMemoryKey(projectId){
  return 'agentflow.sopLaunch.'+String(state.currentUser?.id||0)+'.'+projectId;
}
function readSOPLaunch(projectId){
  try{return JSON.parse(localStorage.getItem(sopLaunchMemoryKey(projectId))||'{}')||{}}
  catch{return {}}
}
function rememberSOPLaunch(projectId,workflowId,payload){
  const saved=readSOPLaunch(projectId),execution=payload.execution;
  saved.workflowId=workflowId;
  delete saved.requirementDirectories;
  saved.mode=execution.mode;
  saved.source=Array.isArray(execution.sourcePaths)?'directory':payload.useIssueRepositories?'issue':payload.repositoryId?'repo:'+payload.repositoryId:'';
  if(execution.mode==='runner'){
    if(execution.runnerId!==saved.runnerId){
      delete saved.directory;
      delete saved.directories;
      delete saved.sourceGroups;
    }
    saved.runnerId=execution.runnerId;
    if(Array.isArray(execution.sourcePaths)){
      saved.directories=execution.sourcePaths;
      saved.sourceGroups={...saved.sourceGroups,...execution.sourceGroups};
      delete saved.directory;
      saved.localSource='directory';
    }else if(payload.repositoryId)saved.localSource='git';
  }
  if(payload.repositoryId)saved.repositoryId=payload.repositoryId;
  try{localStorage.setItem(sopLaunchMemoryKey(projectId),JSON.stringify(saved))}catch{}
}
function switchSOPLaunchSourceRunner(id){
  if(id===launchSourceRunner)return;
  launchSourceRunner=id;
  const saved=readSOPLaunch(launchProjectID);
  launchPaths=id&&id===saved.runnerId?[...(saved.directories||[saved.directory].filter(Boolean))]:[];
  launchSourceGroups=id&&id===saved.runnerId?{...saved.sourceGroups}:{};
  $('#sopLaunchPath').value='';
}
function sopLaunchSelectedPaths(){
  const pending=$('#sopLaunchPath').value.trim().replace(/\/+$/,'');
  return pending&&!launchPaths.includes(pending)?[...launchPaths,pending]:launchPaths.slice();
}
function paintSOPLaunchDirectorySelection(){
  const list=$('#sopLaunchSelectedDirectories');
  list.hidden=!launchPaths.length;
  list.replaceChildren(...launchPaths.map(path=>{
    const row=document.createElement('li');
    const label=document.createElement('span');
    label.textContent=path;
    const remove=document.createElement('button');
    remove.type='button';
    remove.className='button ghost small';
    remove.textContent='移除';
    remove.setAttribute('aria-label','移除 '+path);
    remove.onclick=()=>{
      launchPaths=launchPaths.filter(candidate=>candidate!==path);
      paintSOPLaunch();
      rememberSOPLaunchChoice();
    };
    row.append(label,remove);
    return row;
  }));
  const pending=$('#sopLaunchPath').value.trim();
  $('#sopLaunchAddDirectory').disabled=!pending;
  $('#sopLaunchUseDirectory').disabled=!launchDirectory?.selectable||launchPaths.includes(launchDirectory?.path);
}
function addSOPLaunchDirectory(path){
  const selected=path.trim().replace(/\/+$/,'');
  if(selected&&!launchPaths.includes(selected))launchPaths.push(selected);
  if(!launchDirectory||$('#sopLaunchPath').value.trim()===path)$('#sopLaunchPath').value='';
  paintSOPLaunch();
  rememberSOPLaunchChoice();
}
function openSOPLaunch(workflowId,issueDispatch=null){
  const enabled=!!state.data?.capabilities?.personalExecutors;
  launchIssue=issueDispatch;
  $('#sopLaunchSettings').hidden=!enabled;
  $('#runWorkflowChoice').onchange=()=>{
    renderSOPLaunchNodes();
    if(enabled)void loadSOPLaunchOptions();
  };
  $('#runInput').oninput=enabled?()=>paintSOPLaunch():null;
  if(!enabled){renderSOPLaunchNodes();return}
  launchProjectID=launchIssue?.issue.projectId||currentProject()?.id||'';
  launchSourceRunner=null;
  switchSOPLaunchSourceRunner('');
  const select=$('#runWorkflowChoice'),saved=readSOPLaunch(launchProjectID);
  if(!workflowId&&Array.from(select.options).some(option=>option.value===saved.workflowId))select.value=saved.workflowId;
  if(!select.value&&select.options.length)select.selectedIndex=0;
  renderSOPLaunchNodes();
  $('#sopLaunchEnvironment').value=saved.mode==='cloud'?'cloud':'runner';
  $('#sopLaunchLocalBranch').checked=true;
  $('#sopLaunchDetails').open=false;
  $('#sopLaunchEnvironment').onchange=()=>{closeSOPLaunchDirectories();paintSOPLaunchSources(false);paintSOPLaunch();rememberSOPLaunchChoice()};
  $('#sopLaunchMachine').onchange=()=>{
    closeSOPLaunchDirectories();
    switchSOPLaunchSourceRunner($('#sopLaunchMachine').value);
    paintSOPLaunch();
    rememberSOPLaunchChoice();
  };
  $('#sopLaunchSource').onchange=()=>{closeSOPLaunchDirectories();paintSOPLaunch();rememberSOPLaunchChoice()};
  $('#sopLaunchPath').oninput=()=>paintSOPLaunch();
  $('#sopLaunchPath').onkeydown=event=>{
    if(event.key==='Enter'){
      event.preventDefault();
      addSOPLaunchDirectory(event.currentTarget.value);
    }
  };
  $('#sopLaunchAddDirectory').onclick=()=>addSOPLaunchDirectory($('#sopLaunchPath').value);
  $('#sopLaunchBrowse').onclick=()=>{
    if($('#sopLaunchDirectoryBrowser').hidden)void loadSOPLaunchDirectories('');
    else{closeSOPLaunchDirectories();paintSOPLaunch()}
  };
  $('#sopLaunchParent').onclick=()=>loadSOPLaunchDirectories(launchDirectory?.parent||'');
  $('#sopLaunchUseDirectory').onclick=()=>{
    if(!launchDirectory?.selectable)return;
    addSOPLaunchDirectory(launchDirectory.path);
  };
  $('#sopLaunchEdit').onclick=()=>{
    const id=select.value;
    if(!id)return;
    $('#runModal').classList.remove('open');
    openSOPDesigner(id);
  };
  void loadSOPLaunchOptions();
}
function renderSOPLaunchNodes(){
  const workflow=(state.data.workflows||[]).find(item=>item.id===$('#runWorkflowChoice').value);
  const nodes=workflow?.tags?.includes('selectable-nodes')?workflow.nodes||[]:[];
  const details=$('#sopLaunchNodes'),presets=$('#sopLaunchNodePresets'),list=$('#sopLaunchNodeList');
  details.hidden=!nodes.length;
  details.open=false;
  presets.replaceChildren();
  list.replaceChildren();
  for(const node of nodes){
    const label=document.createElement('label'),check=document.createElement('input');
    check.type='checkbox';
    check.value=node.id;
    check.dataset.group=node.launchGroup||'';
    check.checked=true;
    check.onchange=updateSOPLaunchNodes;
    label.append(check,document.createTextNode(node.name));
    list.append(label);
  }
  const nodeIDs=new Set(nodes.map(node=>node.id));
  const groups=new Set(nodes.map(node=>node.launchGroup));
  const designNodes=['outline','scope','architecture','design-accept'];
  const hasSpec=nodeIDs.has('development-spec')||(nodeIDs.has('backend-spec')&&nodeIDs.has('frontend-spec'));
  const choices=[['全部节点',()=>true]];
  if(hasSpec&&designNodes.every(id=>nodeIDs.has(id))){
    choices.push(['仅开发',check=>!designNodes.includes(check.value)]);
  }
  for(const [group,title] of [['frontend','仅前端'],['backend','仅后端']]){
    if(groups.has(group))choices.push([title,check=>!check.dataset.group||check.dataset.group===group]);
  }
  for(const [title,include] of choices){
    if(!nodes.length)break;
    const button=document.createElement('button');
    button.type='button';
    button.className='button ghost small';
    button.textContent=title;
    button.onclick=()=>{
      for(const check of list.querySelectorAll('input'))check.checked=include(check);
      updateSOPLaunchNodes();
    };
    presets.append(button);
  }
  paintSOPLaunchNodeCount();
}
function sopLaunchDisabledNodes(){
  return [...$('#sopLaunchNodeList').querySelectorAll('input:not(:checked)')].map(check=>check.value);
}
function paintSOPLaunchNodeCount(){
  const total=$('#sopLaunchNodeList').querySelectorAll('input').length;
  const count=total-sopLaunchDisabledNodes().length;
  $('#sopLaunchNodeSummary').textContent=`本次运行节点（${count} / ${total}）`;
  const status=$('#sopLaunchSelectionStatus');
  status.hidden=!total||count>0;
  status.textContent=status.hidden?'':'至少选择一个 SOP 节点';
  const confirm=$('#confirmRun');
  confirm.disabled=!!confirm.dataset.starting||!$('#runWorkflowChoice').value||!status.hidden;
  return status.hidden;
}
function updateSOPLaunchNodes(){
  if(paintSOPLaunchNodeCount()&&state.data?.capabilities?.personalExecutors)void loadSOPLaunchOptions(true);
  else if(state.data?.capabilities?.personalExecutors){
    ++launchRevision;
    launchOptions=null;
    $('#sopLaunchStatus').textContent='';
  }
}
async function loadSOPLaunchOptions(keepSelection=false){
  const revision=++launchRevision,workflowId=$('#runWorkflowChoice').value;
  const previousMachine=$('#sopLaunchMachine').value,previousSource=$('#sopLaunchSource').value;
  launchOptions=null;
  closeSOPLaunchDirectories();
  $('#sopLaunchStatus').textContent=workflowId?'正在检查执行环境…':'暂无可运行的 SOP';
  $('#sopLaunchCLIList').textContent='';
  $('#sopLaunchSummary').textContent='';
  $('#sopLaunchSource').replaceChildren();
  $('#sopLaunchMachine').replaceChildren();
  $('#sopLaunchDirectoryField').hidden=true;
  $('#sopLaunchSourceGroups').hidden=true;
  $('#confirmRun').disabled=true;
  if(!launchProjectID||!workflowId)return;
  try{
    const query=new URLSearchParams({projectId:launchProjectID,workflowId});
    for(const id of sopLaunchDisabledNodes())query.append('disabledNodeId',id);
    const options=await api('/api/sop-launch/options?'+query,{silent:true});
    if(revision!==launchRevision)return;
    launchOptions=options;
    const saved=readSOPLaunch(launchProjectID),machine=$('#sopLaunchMachine');
    machine.replaceChildren(...options.runners.map(runner=>new Option(runner.name+(runner.error?' · '+runner.error:''),runner.id)));
    const preferred=[keepSelection&&previousMachine,saved.runnerId,options.defaultRunner].find(id=>options.runners.some(runner=>runner.id===id));
    if(preferred)machine.value=preferred;
    switchSOPLaunchSourceRunner(machine.value);
    const cloud=$('#sopLaunchEnvironment').options[1];
    cloud.disabled=!!options.cloud.error;
    cloud.textContent=cloud.disabled?'云端（暂不可用）':options.cloud.auth?.codex==='sandbox_login'?'平台 Docker 沙箱':'云端';
    if(cloud.disabled)$('#sopLaunchEnvironment').value='runner';
    else if(!options.runners.length)$('#sopLaunchEnvironment').value='cloud';
    paintSOPLaunchSources(!keepSelection,previousSource);
    paintSOPLaunch();
  }catch(error){
    if(revision===launchRevision)$('#sopLaunchStatus').textContent=error.message;
  }
}
function paintSOPLaunchSources(first,previousSource){
  const source=$('#sopLaunchSource'),mode=$('#sopLaunchEnvironment').value;
  const saved=readSOPLaunch(launchProjectID);
  const project=(state.data.projects||[]).find(project=>project.id===launchProjectID);
  const repos=(state.data.repositories||[]).filter(repo=>repo.projectId===launchProjectID&&repo.cloneUrl);
  const available=[new Option(launchOptions?.requiresSource?'请选择代码来源':'无需代码','')];
  if(mode==='runner')available.push(new Option('本机目录副本','directory'));
  const issue=launchIssue?.issue;
  const bound=issue&&(issue.repositoryIds?.length?issue.repositoryIds:[issue.repositoryId||project?.defaultRepositoryId].filter(Boolean));
  if(bound?.length&&bound.every(id=>repos.some(repo=>repo.id===id)))available.push(new Option('需求绑定的 Git 仓库','issue'));
  for(const repo of repos)available.push(new Option(repo.name||repo.id,'repo:'+repo.id));
  const rememberedRepo=repos.find(repo=>repo.id===saved.repositoryId)||repos.find(repo=>repo.id===project?.defaultRepositoryId);
  let choice=previousSource??source.value;
  if(first||!available.some(option=>option.value===choice)){
    const remembered=saved.source??(saved.localSource==='git'&&saved.repositoryId?'repo:'+saved.repositoryId:saved.localSource==='directory'?'directory':null);
    choice='';
    if(available.some(option=>option.value===remembered)&&
       (remembered!==''||!launchOptions?.requiresSource)&&
       (remembered!=='directory'||sopLaunchSelectedPaths().length))choice=remembered;
    else if(available.some(option=>option.value==='issue'))choice='issue';
    else if(mode==='runner'&&launchOptions?.requiresSource&&sopLaunchSelectedPaths().length)choice='directory';
    else if(rememberedRepo&&launchOptions?.requiresSource)choice='repo:'+rememberedRepo.id;
    else if(mode==='runner'&&launchOptions?.requiresSource)choice='directory';
  }
  source.replaceChildren(...available);
  source.value=choice;
}
function launchMachine(){
  return $('#sopLaunchEnvironment').value==='cloud'
    ?launchOptions?.cloud
    :launchOptions?.runners.find(runner=>runner.id===$('#sopLaunchMachine').value);
}
function paintSOPLaunchSourceGroups(active, paths){
  const field=$('#sopLaunchSourceGroups');
  const groups=active&&paths.length>1?launchOptions.localSourceGroups||[]:[];
  field.hidden=!groups.length;
  const used=new Set(groups.map(group=>launchSourceGroups[group]).filter(path=>paths.includes(path)));
  const patterns={backend:/(?:^|[-_])(backend|server|api)(?:$|[-_])/i,frontend:/(?:^|[-_])(frontend|web|client|ui)(?:$|[-_])/i};
  const labels={backend:'后端目录',frontend:'前端目录'};
  const missing=[];
  for(const group of groups){
    if(paths.includes(launchSourceGroups[group]))continue;
    const matches=paths.filter(path=>!used.has(path)&&patterns[group].test(path.split('/').at(-1)));
    launchSourceGroups[group]=matches.length===1?matches[0]:'';
    if(launchSourceGroups[group])used.add(launchSourceGroups[group]);
    else missing.push(group);
  }
  const remaining=paths.filter(path=>!used.has(path));
  if(remaining.length===1&&missing.length===1&&groups.length===2)launchSourceGroups[missing[0]]=remaining[0];
  const optionsKey=JSON.stringify([groups,paths]);
  if(field.dataset.optionsKey!==optionsKey){
    field.dataset.optionsKey=optionsKey;
    field.replaceChildren(...groups.map(group=>{
      const label=document.createElement('label');
      label.className='modal-label';
      label.textContent=labels[group];
      const select=document.createElement('select');
      select.className='select';
      select.dataset.sourceGroup=group;
      select.setAttribute('aria-label',labels[group]);
      select.replaceChildren(new Option('请选择目录',''),...paths.map(path=>{
        const option=new Option(path.split('/').at(-1),path);
        option.dataset.description=path;
        return option;
      }));
      select.onchange=()=>{
        launchSourceGroups[group]=select.value;
        paintSOPLaunch();
        rememberSOPLaunchChoice();
      };
      const fullPath=document.createElement('span');
      fullPath.id='sopLaunchPath-'+group;
      fullPath.className='sop-launch-group-path';
      select.setAttribute('aria-describedby',fullPath.id);
      label.append(select,fullPath);
      return label;
    }));
  }
  for(const select of field.querySelectorAll('select')){
    const path=launchSourceGroups[select.dataset.sourceGroup]||'';
    if(select.value!==path)select.value=path;
    select.title=path;
    const fullPath=select.nextElementSibling;
    fullPath.textContent=path;
    fullPath.hidden=!path;
  }
  const selected=groups.map(group=>launchSourceGroups[group]);
  if(selected.some(path=>!paths.includes(path)))return '请选择前端或后端节点对应的代码目录';
  if(new Set(selected).size!==selected.length)return '前端和后端必须使用不同的代码目录';
  return '';
}
function paintSOPLaunch(){
  if(!launchOptions)return;
  const mode=$('#sopLaunchEnvironment').value,source=$('#sopLaunchSource'),runner=launchMachine();
  const paths=sopLaunchSelectedPaths(),directory=source.value==='directory';
  const clis=launchOptions.clis.filter(item=>item.name);
  const cliNames=[...new Set(clis.map(item=>item.name))];
  const workflow=(state.data.workflows||[]).find(item=>item.id===$('#runWorkflowChoice').value);
  const sandbox=(state.data.sandboxes||[]).find(item=>item.id===workflow?.sandboxProfileId);
  const sandboxLabel=({native:'原生沙箱',docker:'Docker 沙箱',local:'本机进程'})[sandbox?.driver]||sandbox?.name||'SOP 默认沙箱';
  const sourceLabel=directory?(paths.length===1?paths[0].split('/').at(-1)+' 副本':paths.length>1?paths.length+' 个本机目录副本':'本机目录副本'):source.selectedOptions[0]?.textContent||'';
  $('#sopLaunchDirectoryField').hidden=!directory;
  const bindingError=paintSOPLaunchSourceGroups(directory,paths);
  const canDeliver=directory&&paths.length&&launchOptions.localBranchDelivery;
  $('#sopLaunchLocalBranchField').hidden=!canDeliver||!runner?.localBranchDelivery;
  $('#sopLaunchLocalBranchHint').hidden=!canDeliver||!!runner?.localBranchDelivery;
  $('#sopLaunchMachineField').hidden=mode!=='runner'||launchOptions.runners.length<2;
  $('#sopLaunchSummary').textContent=[runner?.name||'未连接本机 Runner',sandboxLabel,sourceLabel,cliNames.join(' / ')].filter(Boolean).join(' · ');
  $('#sopLaunchCLIList').textContent=clis.map(item=>{
    const auth=runner?.auth?.[item.provider];
    return item.node+' '+item.name+(auth==='sandbox_login'?'（沙箱 ChatGPT）':auth==='local'?'（本机登录）':auth==='personal'?'（个人 Key）':'');
  }).join('、')||'此 SOP 只运行脚本或人工确认。';
  let error=runner?.error||(!runner?'请在「执行机器」接入你的 Mac 并设为默认':'');
  if(!error&&(directory&&!paths.length||launchOptions.requiresSource&&!source.value))error='请选择本次使用的代码来源';
  if(!error&&directory){
    if((launchOptions.localSourceGroups||[]).length===2&&paths.length<2)error='前后端并行需要分别选择前端和后端目录';
    else if(paths.length>1&&!runner?.isolatedLocalSources)error='升级本机 Runner 后可使用多目录 Git 隔离';
    else error=bindingError;
  }
  $('#sopLaunchStatus').textContent=error;
  $('#confirmRun').disabled=!!error||!$('#runInput').value.trim()||!!$('#confirmRun').dataset.starting;
  const browse=$('#sopLaunchBrowse');
  browse.disabled=!runner?.id;
  browse.textContent=$('#sopLaunchDirectoryBrowser').hidden?'浏览目录':'收起目录';
  paintSOPLaunchDirectorySelection();
}
function sopLaunchPayload(){
  paintSOPLaunch();
  if(!launchOptions||$('#confirmRun').disabled)return null;
  return sopLaunchSelection(sopLaunchSelectedPaths());
}
function rememberSOPLaunchChoice(){
  if(launchOptions)rememberSOPLaunch(launchProjectID,$('#runWorkflowChoice').value,sopLaunchSelection(launchPaths.slice()));
}
function sopLaunchSelection(paths){
  const mode=$('#sopLaunchEnvironment').value,source=$('#sopLaunchSource').value;
  const execution={mode};
  if(mode==='runner')execution.runnerId=$('#sopLaunchMachine').value;
  if(source==='directory'){
    execution.sourcePaths=paths;
    if(paths.length>1)execution.sourceGroups=Object.fromEntries((launchOptions.localSourceGroups||[])
      .filter(group=>paths.includes(launchSourceGroups[group])).map(group=>[group,launchSourceGroups[group]]));
    if(launchOptions.localBranchDelivery&&launchMachine()?.localBranchDelivery&&$('#sopLaunchLocalBranch').checked)execution.localBranchDelivery=true;
  }
  return {execution,...(source.startsWith('repo:')?{repositoryId:source.slice(5)}:{}),...(source==='issue'?{useIssueRepositories:true}:{})};
}
function closeSOPLaunchDirectories(){
  launchDirectoryRevision++;
  launchDirectory=null;
  $('#sopLaunchDirectoryBrowser').hidden=true;
}
async function loadSOPLaunchDirectories(path){
  const runnerId=$('#sopLaunchMachine').value;
  if(!runnerId)return;
  const revision=++launchDirectoryRevision,browser=$('#sopLaunchDirectoryBrowser'),list=$('#sopLaunchDirectoryList');
  browser.hidden=false;
  $('#sopLaunchBrowse').textContent='收起目录';
  launchDirectory=null;
  $('#sopLaunchUseDirectory').disabled=true;
  $('#sopLaunchParent').disabled=true;
  $('#sopLaunchDirectoryLabel').textContent='正在读取目录…';
  list.replaceChildren();
  try{
    const directory=await api('/api/sop-launch/runners/'+encodeURIComponent(runnerId)+'/directories?'+new URLSearchParams({path}),{silent:true});
    if(revision!==launchDirectoryRevision)return;
    launchDirectory=directory;
    $('#sopLaunchDirectoryLabel').textContent=directory.path||'可访问位置';
    $('#sopLaunchParent').disabled=!directory.path;
    paintSOPLaunchDirectorySelection();
    list.replaceChildren(...directory.directories.map(path=>{
      const button=document.createElement('button');
      button.type='button';
      button.className='button ghost small';
      button.textContent=directory.path?path.split('/').at(-1):path;
      button.title=path;
      button.onclick=()=>loadSOPLaunchDirectories(path);
      return button;
    }));
  }catch(error){
    if(revision===launchDirectoryRevision)$('#sopLaunchDirectoryLabel').textContent=error.message;
  }
}
