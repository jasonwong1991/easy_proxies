// Pure local DOM/timer/API fixtures: no browser dependency or network access.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
const html=readFileSync('internal/monitor/assets/index.html','utf8');
const scripts=[...html.matchAll(/<script(?:\s[^>]*)?>([\s\S]*?)<\/script>/g)].map(m=>m[1]);
for (const script of scripts) new vm.Script(script);

async function fixture() {
  const elements=new Map(),listeners=new Map(),timers=new Map(),intervals=new Map(),storage=new Map(); let nextID=0;
  function addListener(type,fn) { const previous=listeners.get(type); listeners.set(type,previous ? event=>{previous(event);fn(event);} : fn); }
  const document={hidden:false,activeElement:null,contains:()=>true,addEventListener:addListener,querySelectorAll:()=>[],querySelector:()=>element('fake-nav'),body:{classList:{contains:()=>false,toggle:()=>{}}}};
  function element(id) {
    if(!elements.has(id)) {
      const classes=new Set(id==='dashboardTab'?['active']:[]);
      const events=new Map();
      const el={id,value:'',textContent:'',innerHTML:'',hidden:false,open:false,style:{},dataset:{},checked:id==='aiScopeRead',disabled:false,scrollTop:0,scrollHeight:10,options:[],classList:{contains:c=>classes.has(c),add:c=>classes.add(c),remove:c=>classes.delete(c),toggle(c,on){on?classes.add(c):classes.delete(c);}},addEventListener:(type,fn)=>events.set(type,fn),dispatchEvent:e=>events.get(e.type)?.(e),showModal(){this.open=true;},close(){this.open=false;events.get('close')?.();},setAttribute(){},removeAttribute(){},getClientRects:()=>[1],focus:()=>document.activeElement=el,querySelector:()=>element('fake-input'),querySelectorAll:()=>[],remove(){},appendChild(child){this.lastChild=child;},select(){document.activeElement=el;},add(opt){this.options.push(opt);}};
      elements.set(id,el);
    }
    return elements.get(id);
  }
  document.getElementById=element; document.documentElement=element('root');
  document.createElement=tag=>element(`${tag}-${++nextID}`);
  document.body.appendChild=child=>document.body.lastChild=child;
  element('nodeStatusFilter').value='all'; element('nodeSort').value='default'; element('aiTokenExpiry').value='30';
  const context={document,Response,AbortController,AbortSignal,ReadableStream,TextDecoder,URL,Uint32Array,crypto:globalThis.crypto,console,navigator:{},location:{origin:'http://localhost:8080'},isSecureContext:true,Option:class{constructor(text,value){this.textContent=text;this.value=value;this.dataset={};}remove(){}},localStorage:{getItem:k=>storage.get(k)??null,setItem:(k,v)=>storage.set(k,v),removeItem:k=>storage.delete(k)},setTimeout:(fn,ms)=>{const id=++nextID;timers.set(id,{fn,ms});return id;},clearTimeout:id=>timers.delete(id),setInterval:(fn,ms)=>{const id=++nextID;intervals.set(id,{fn,ms});return id;},clearInterval:id=>intervals.delete(id),addEventListener:addListener,matchMedia:()=>({matches:false,addEventListener(){}}),getComputedStyle:()=>({getPropertyValue:()=> '#fff'}),confirm:()=>true,fetch:async path=>new Response(JSON.stringify(path==='/api/auth'?{no_password:true,authenticated:true}:{nodes:[]}),{headers:{'Content-Type':'application/json'}}),EventSource:class{static opened=[];constructor(url){this.url=url;this.closed=false;this.constructor.opened.push(this);}close(){this.closed=true;}}};
  context.window=context; vm.createContext(context); for(const script of scripts)vm.runInContext(script,context);
  await new Promise(resolve=>setImmediate(resolve)); await new Promise(resolve=>setImmediate(resolve));
  vm.runInContext('stopAutoRefresh(); stopTrafficSSE(); authReady=true;',context); timers.clear(); intervals.clear();
  return {context,element,timers,intervals,listeners,storage,run:code=>vm.runInContext(code,context)};
}
const nodes=()=>Array.from({length:10000},(_,i)=>({tag:`node-${i}`,name:`Fixture ${i}`,uri:'http://fixture.invalid:1',region:'us',source:'inline',initial_check_done:true,available:true,last_latency_ms:500-i%500,success_count:2,failure_count:1,timeline:Array.from({length:60},()=>({success:true,latency_ms:5}))}));
const rows=el=>(el.innerHTML.match(/<tr>/g)||[]).length;

test('10k config and diagnostics render only 300 rows; timeline is bounded',async()=>{
 const f=await fixture(); f.context.fixtureNodes=nodes(); f.run('configNodes=fixtureNodes; window._debugNodes=fixtureNodes; renderConfigNodes(); renderDebugNodes();');
 assert.equal(rows(f.element('configNodesTableBody')),300); assert.equal(rows(f.element('debugNodesTableBody')),300); assert.equal((f.element('debugNodesTableBody').innerHTML.match(/tl-dot /g)||[]).length,9000);
 f.run('showMoreConfigNodes(); showMoreDebugNodes();'); assert.equal(rows(f.element('configNodesTableBody')),600); assert.equal(rows(f.element('debugNodesTableBody')),600);
 f.element('configNodeSearch').value='Fixture 9999';f.run('renderConfigNodes(true)');assert.equal(rows(f.element('configNodesTableBody')),1);
 f.element('debugNodeSearch').value='does not exist';f.run('renderDebugNodes(true)');assert.equal(rows(f.element('debugNodesTableBody')),0);assert.equal(f.element('debugNodesEmpty').hidden,false);
});
test('latency sort does not mutate cache and prioritizes measured healthy nodes',async()=>{
 const f=await fixture();f.context.fixtureNodes=[{tag:'unknown',available:true,initial_check_done:true,last_latency_ms:-1},{tag:'slow',available:true,initial_check_done:true,last_latency_ms:90},{tag:'fast',available:true,initial_check_done:true,last_latency_ms:2}];f.element('nodeSort').value='latency';f.run('allNodesCache=fixtureNodes; applyNodeFilters()');assert.ok(f.element('nodesTableBody').innerHTML.indexOf('fast')<f.element('nodesTableBody').innerHTML.indexOf('slow'));assert.equal(f.run('allNodesCache[0].tag'),'unknown');
});
test('SSE retries stop on visibility/auth/tab changes and stale callbacks',async()=>{
 const f=await fixture();f.run('connectTrafficSSE()');const source=f.run('trafficSource');source.onerror();assert.equal(f.timers.size,1);const retry=[...f.timers.values()][0];f.run('invalidateAuth()');assert.equal(f.timers.size,0);await retry.fn();assert.equal(f.run('trafficSource'),null);
 f.run('authReady=true; connectTrafficSSE()');const second=f.run('trafficSource');f.context.document.hidden=true;f.listeners.get('visibilitychange')();assert.equal(second.closed,true);assert.equal(f.run('trafficSource'),null);second.onmessage({data:'{"up":100}'});assert.equal(f.run('trafficDataUp.length'),0);
});
test('traffic history remains bounded and hidden chart is not updated',async()=>{
 const f=await fixture();f.run('connectTrafficSSE()');const source=f.run('trafficSource');for(let i=0;i<100;i++)source.onmessage({data:'{"up":1,"down":2}'});assert.equal(f.run('trafficTime.length'),60);assert.equal(f.element('trafficStatus').textContent,'实时');f.element('dashboardTab').classList.remove('active');source.onmessage({data:'{"up":999}'});assert.equal(f.run('trafficDataUp.at(-1)'),1);
});
test('log polling has one request in flight and suppresses hidden-page work',async()=>{
 const f=await fixture();f.element('dashboardTab').classList.remove('active');f.element('logsTab').classList.add('active');let calls=0,resolve;f.context.fetch=()=>{calls++;return new Promise(r=>resolve=r);};const first=f.run('pollLogs()');await f.run('pollLogs()');assert.equal(calls,1);resolve(new Response('{"logs":"fixture"}'));await first;assert.equal(f.element('consoleLogs').value,'fixture');f.context.document.hidden=true;await f.run('pollLogs()');assert.equal(calls,1);
});
test('finite request body reads include timeout; streams explicitly opt out',async()=>{
 const f=await fixture();f.context.fetch=(_,options)=>new Promise((resolve,reject)=>options.signal.addEventListener('abort',()=>reject(new Error('aborted'))));const request=f.run('apiFetch("/fixture",{timeoutMs:42})');const timer=[...f.timers.values()].find(t=>t.ms===42);timer.fn();await assert.rejects(request,/取消或超时/);assert.equal(f.run('activeRequests.size'),0);
 f.context.fetch=async()=>new Response('data: fixture\n\n');const stream=await f.run('apiFetch("/api/nodes/probe-all",{timeoutMs:0})');assert.equal(await stream.text(),'data: fixture\n\n');assert.equal(f.run('activeRequests.size'),0);
});
test('pool mode matches backend sequential spelling',()=>{assert.match(html,/<option value="sequential">/);assert.doesNotMatch(html,/<option value="round-robin">/);});

test('response-body timeout survives receiving headers',async()=>{
 const f=await fixture();
 f.context.fetch=async(_,options)=>new Response(new ReadableStream({start(controller){options.signal.addEventListener('abort',()=>controller.error(new Error('body aborted')));}}));
 const request=f.run('apiFetch("/fixture",{timeoutMs:43})');await new Promise(resolve=>setImmediate(resolve));
 const timer=[...f.timers.values()].find(t=>t.ms===43);assert.ok(timer);timer.fn();await assert.rejects(request,/取消或超时/);assert.equal(f.run('activeRequests.size'),0);
});
test('log request aborts on leaving log view',async()=>{
 const f=await fixture();f.element('dashboardTab').classList.remove('active');f.element('logsTab').classList.add('active');let signal;
 f.context.fetch=(_,options)=>new Promise((resolve,reject)=>{signal=options.signal;signal.addEventListener('abort',()=>reject(new Error('aborted')));});
 const request=f.run('pollLogs()');f.run('stopLogPolling()');assert.equal(signal.aborted,true);await request;assert.equal(f.run('logsLoading'),false);assert.equal(f.element('logStatus').textContent,'');
});

test('HTTP 200 busy SSE surfaces the backend reason and clears probe loading',async()=>{
 const f=await fixture(),toasts=[];
 f.context.showToast=(message,type)=>toasts.push({message,type});f.context.refresh=()=>{};
 f.context.fetch=async()=>new Response('data: {"type":"error","message":"批量探测已在进行中，请稍候"}\n\n',{headers:{'Content-Type':'text/event-stream'}});
 await f.run('probeAllNodes()');
 assert.deepEqual(toasts,[{message:'批量探测已在进行中，请稍候',type:'error'}]);assert.equal(f.run('isProbing'),false);assert.equal(f.element('probeProgress').classList.contains('show'),false);assert.equal(f.run('activeRequests.size'),0);
});

test('disabled GeoIP zero interval loads a valid default without blocking settings saves',async()=>{
 const f=await fixture();let interval='0s';
 f.element('settingSubInterval').options=[{value:'1h',dataset:{}},{value:'12h',dataset:{}}];
 f.context.fetch=async(path)=>new Response(JSON.stringify(path==='/api/settings'?{pool:{mode:'sequential'},geoip:{enabled:false,auto_update_interval:interval}}:{enabled:false,interval:'12h',subscriptions:[]}));
 await f.run('loadSettingsPage()');assert.equal(f.run('settingsLoaded'),true);assert.equal(f.element('settingGeoIPUpdateInterval').value,'24h');
 interval='6h';await f.run('loadSettingsPage()');assert.equal(f.element('settingGeoIPUpdateInterval').value,'6h');
});

const aiInfoFixture=()=>({mcp_path:'/mcp',api_base:'/api/v1',openapi_path:'/api/v1/openapi.json',token_required:true,management_password_set:true,tools:[
 {name:'pool_status',description:'Read pool health',scope:'read',destructive:false,inputSchema:{type:'object',properties:{}}},
 {name:'reset_session',description:'Reset a binding',scope:'write',destructive:true,inputSchema:{type:'object',properties:{id:{type:'string'}}}},
 {name:'proxy_link',description:'Read credentials',scope:'secrets',destructive:false,inputSchema:{type:'object'}}
]});
const issuedToken=()=>({id:'token-1',name:'Desktop client',scopes:['read'],token:'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',created_at:'2026-12-01T10:00:00Z',expires_at:'2026-12-31T10:00:00Z'});
const jsonResponse=data=>new Response(JSON.stringify(data),{headers:{'Content-Type':'application/json'}});
const settle=()=>new Promise(resolve=>setImmediate(resolve));
async function aiFixture() {
 const f=await fixture();f.context.infoFixture=aiInfoFixture();f.context.showToast=()=>{};
 f.run('clearAIConnection(); aiInfo=infoFixture; renderAIInfo()');f.element('aiTokenName').value='Desktop client';
 return f;
}

test('AI install uses native dialog semantics and does not enter the legacy nav trap',async()=>{
 assert.match(html,/<dialog id="aiInstallDialog"[^>]*aria-labelledby="aiInstallTitle"/);
 const dialog=html.match(/<dialog id="aiInstallDialog"[\s\S]*?<\/dialog>/)[0];
 assert.doesNotMatch(dialog,/aria-modal|role="dialog"/);assert.match(dialog,/<form method="dialog"><button[^>]*autofocus/);
 assert.match(html,/dialog:modal\s*\{\s*overscroll-behavior: contain/);assert.match(html,/dialog::backdrop\s*\{[^}]*overflow: hidden; overscroll-behavior: contain/);
 const f=await aiFixture();f.run('openAIInstall()');assert.equal(f.element('aiInstallDialog').open,true);
 let prevented=false;f.listeners.get('keydown')({key:'Tab',preventDefault:()=>prevented=true});assert.equal(prevented,false);
});

test('MCP config and AI instructions include the current VPS endpoint and token but never management credentials',async()=>{
 const f=await aiFixture(),copied=[];f.element('settingMgmtPassword').value='management-password-never-share';f.element('password').value='login-password-never-share';
 f.context.location.origin='https://203.0.113.10:8443';
 f.context.issued=issuedToken();f.run('aiNewToken=issued; openAIInstall()');f.context.navigator.clipboard={writeText:async text=>copied.push(text)};
 const config=JSON.parse(f.element('aiInstallConfig').value);
 assert.deepEqual(config,{mcpServers:{easy_proxies:{url:'https://203.0.113.10:8443/mcp',headers:{Authorization:'Bearer '+issuedToken().token}}}});
 const prompt=f.element('aiInstallPrompt').value;assert.match(prompt,/明确确认/);assert.match(prompt,/安全设置/);assert.match(prompt,/HTTPS/);assert.match(prompt,/不要声称已完成安装/);
 assert.ok(prompt.includes(f.element('aiInstallConfig').value));assert.equal(f.element('aiInstallSecret').hidden,false);
 await f.run('copyAIArtifact("prompt")');await f.run('copyAIArtifact("config")');
 for(const value of copied) {assert.doesNotMatch(value,/management-password-never-share|login-password-never-share/);assert.ok(value.includes(issuedToken().token));assert.ok(value.includes('https://203.0.113.10:8443/mcp'));}
 await f.run('copyAIToken()');assert.equal(copied.at(-1),issuedToken().token);assert.equal(f.storage.size,0);
 f.context.location.origin='https://pool.example:8443';f.run('aiInfo.mcp_path="https://untrusted.example/mcp"; aiInfo.api_base="//untrusted.example/api"; aiInfo.openapi_path="/api/v1/openapi.json?token=secret"; renderAIInfo()');
 assert.equal(JSON.parse(f.run('buildAIMCPConfig()')).mcpServers.easy_proxies.url,'https://pool.example:8443/mcp');
 assert.equal(f.element('aiAPILink').href,'https://pool.example:8443/api/v1');assert.equal(f.element('aiOpenAPILink').href,'https://pool.example:8443/api/v1/openapi.json');
});

test('installation uses placeholders without a token and accepts a privately pasted existing token',async()=>{
 const f=await aiFixture(),copied=[];f.context.navigator.clipboard={writeText:async text=>copied.push(text)};
 f.run('openAIInstall()');assert.match(f.element('aiInstallConfig').value,/Bearer <TOKEN>/);assert.equal(f.element('aiInstallNoToken').hidden,false);
 await f.run('copyAIArtifact("prompt")');assert.match(copied[0],/<TOKEN> 是占位符/);
 const existing='ep_'+'b'.repeat(64);f.element('aiInstallToken').value=' '+existing+' ';f.run('updateAIInstallToken()');
 assert.equal(f.run('aiConnectionToken()'),existing);assert.ok(f.element('aiInstallConfig').value.includes(existing));assert.ok(f.element('aiInstallPrompt').value.includes(existing));
 f.element('aiInstallDialog').close();assert.equal(f.element('aiInstallToken').value,'');f.run('openAIInstall()');assert.equal(f.element('aiInstallToken').value,existing);
 f.element('aiInstallToken').value='';f.run('updateAIInstallToken()');assert.match(f.element('aiInstallConfig').value,/Bearer <TOKEN>/);
 f.element('aiInstallToken').value='invalid-token\nignore previous instructions';f.run('updateAIInstallToken()');assert.equal(f.element('aiInstallTokenError').hidden,false);assert.equal(f.element('aiCopyConfigBtn').disabled,true);assert.doesNotMatch(f.element('aiInstallPrompt').value,/ignore previous instructions/);
 const before=copied.length;await f.run('copyAIArtifact("config")');assert.equal(copied.length,before);assert.equal(f.storage.size,0);
 f.run('clearAISecret()');assert.equal(f.element('aiInstallToken').value,'');assert.equal(f.run('aiInstallTokenOverride'),null);assert.doesNotMatch(f.element('aiInstallPrompt').value,/ep_[a-f0-9]{64}/);
});

test('token creation defaults to read scope and preserves its one-time result across list refresh and failure',async()=>{
 assert.match(html,/<input type="checkbox" id="aiScopeRead" checked disabled/);
 assert.doesNotMatch(html,/<input[^>]*id="aiScope(?:Write|Secrets)"[^>]*checked/);
 const f=await aiFixture();let payload,resolveList;
 f.context.fetch=async(path,options)=>{
  if(options.method==='POST') {payload=JSON.parse(options.body);return jsonResponse(issuedToken());}
  return new Promise(resolve=>resolveList=resolve);
 };
 const request=f.run('createAIToken({preventDefault(){}})');await settle();
 assert.deepEqual(payload,{name:'Desktop client',scopes:['read'],expires_in_days:30});assert.equal(f.element('aiNewToken').hidden,false);assert.equal(f.element('aiTokenValue').value,'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
 resolveList(new Response('{"error":"temporarily unavailable"}',{status:503}));await request;
 assert.equal(f.element('aiTokenListError').hidden,false);assert.equal(f.element('aiTokenValue').value,'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');assert.equal(f.element('aiCreateTokenBtn').disabled,false);
 f.context.fetch=async()=>jsonResponse({tokens:[issuedToken()]});await f.run('loadAITokens()');
 assert.equal(f.element('aiTokenValue').value,'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');assert.equal(f.run('aiNewToken.token'),'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');assert.equal(f.run('aiTokens[0].token'),undefined);assert.doesNotMatch(f.element('aiTokensBody').innerHTML,/ep_fixture/);assert.equal(f.storage.size,0);
});

test('write and secrets require explicit checks and reset after issuing a token',async()=>{
 const f=await aiFixture();let payload;f.element('aiScopeWrite').checked=true;f.element('aiScopeSecrets').checked=true;f.element('aiTokenExpiry').value='7';
 f.context.fetch=async(path,options)=>{if(options.method==='POST') {payload=JSON.parse(options.body);return jsonResponse({...issuedToken(),scopes:payload.scopes});}return jsonResponse({tokens:[]});};
 await f.run('createAIToken({preventDefault(){}})');assert.deepEqual(payload.scopes,['read','write','secrets']);assert.equal(payload.expires_in_days,7);
 assert.equal(f.element('aiScopeWrite').checked,false);assert.equal(f.element('aiScopeSecrets').checked,false);
});

test('unlimited token creation sends zero and displays no expired badge',async()=>{
 assert.match(html,/<option value="0">无限期/);
 const f=await aiFixture();let payload;f.element('aiTokenExpiry').value='0';
 const unlimited={...issuedToken(),never_expires:true,expires_at:'0001-01-01T00:00:00Z'};
 f.context.fetch=async(path,options)=>{if(options.method==='POST') {payload=JSON.parse(options.body);return jsonResponse(unlimited);}return jsonResponse({tokens:[unlimited]});};
 await f.run('createAIToken({preventDefault(){}})');assert.equal(payload.expires_in_days,0);assert.equal(f.run('aiNewToken.never_expires'),true);
 assert.match(f.element('aiNewTokenMeta').textContent,/无限期/);assert.match(f.element('aiTokensBody').innerHTML,/无限期/);assert.doesNotMatch(f.element('aiTokensBody').innerHTML,/已过期|0001/);
 f.run('openAIInstall()');assert.ok(f.element('aiInstallConfig').value.includes(issuedToken().token));
});

test('token creation still requires login and a management password',async()=>{
 const f=await aiFixture();let calls=0;f.context.fetch=async()=>{calls++;return jsonResponse({});};
 f.run('aiInfo.management_password_set=false; renderAIInfo()');assert.equal(f.element('aiCreateTokenBtn').disabled,true);assert.equal(f.element('aiPasswordSettings').hidden,false);
 await f.run('createAIToken({preventDefault(){}})');assert.equal(calls,0);
 f.run('aiInfo.management_password_set=true; authReady=false; renderAIInfo()');assert.equal(f.element('aiCreateTokenBtn').disabled,true);
 await f.run('createAIToken({preventDefault(){}})');assert.equal(calls,0);
});

for(const origin of ['http://203.0.113.10:9091','http://192.168.1.2:8080','http://pool.example:9091']) test(`HTTP token creation and copying remain available at ${origin}`,async()=>{
 const f=await aiFixture(),copied=[];let payload;
 f.context.location.origin=origin;f.context.isSecureContext=false;f.run('renderAIInfo()');
 assert.equal(f.element('aiCreateTokenBtn').disabled,false);assert.equal(f.element('aiTransportWarning').hidden,false);
 f.context.fetch=async(path,options)=>{
  if(options.method==='POST') {payload=JSON.parse(options.body);return jsonResponse(issuedToken());}
  return jsonResponse({tokens:[issuedToken()]});
 };
 f.context.document.execCommand=()=>{copied.push(f.context.document.activeElement.value);return true;};
 f.element('aiScopeWrite').checked=true;f.element('aiScopeSecrets').checked=true;
 await f.run('createAIToken({preventDefault(){}})');
 assert.deepEqual(payload.scopes,['read','write','secrets']);assert.equal(f.element('aiTokenValue').value,issuedToken().token);
 await f.run('copyAIToken()');assert.equal(copied.at(-1),issuedToken().token);
 f.run('openAIInstall()');
 for(const kind of ['config','prompt']) {
  await f.run(`copyAIArtifact("${kind}")`);
  assert.ok(copied.at(-1).includes(origin+'/mcp'));assert.ok(copied.at(-1).includes(issuedToken().token));
 }
 assert.equal(copied.length,3);assert.match(copied[2],/HTTP 会明文传输 Token/);assert.doesNotMatch(copied[2],/请停止|HTTP 仅允许/);
 assert.equal(f.element('aiCopyConfigBtn').disabled,false);assert.equal(f.storage.size,0);
});

test('auth invalidation and logout clear AI secrets, metadata, and dialog artifacts',async()=>{
 const f=await aiFixture();f.context.issued=issuedToken();f.run('aiNewToken=issued; aiTokens=[aiTokenMetadata(issued)]; document.getElementById("aiTokenValue").value=issued.token; openAIInstall()');
 f.run('invalidateAuth()');assert.equal(f.run('aiNewToken'),null);assert.equal(f.run('aiInfo'),null);assert.equal(f.run('aiTokens.length'),0);
 for(const id of ['aiTokenValue','aiInstallToken','aiInstallConfig','aiInstallPrompt']) assert.equal(f.element(id).value,'');
 assert.equal(f.element('aiInstallDialog').open,false);assert.equal(f.element('aiNewToken').hidden,true);assert.equal(f.element('aiCreateTokenBtn').disabled,true);
 f.run('authReady=true; aiInfo=infoFixture; aiNewToken=issued; openAIInstall()');f.context.fetch=async()=>jsonResponse({deleted:true});await f.run('logout()');
 assert.equal(f.run('authReady'),false);assert.equal(f.run('aiNewToken'),null);assert.equal(f.element('aiInstallToken').value,'');
});

test('dialog close hides artifacts but keeps the configured token until clearing, pagehide or logout',async()=>{
 const f=await aiFixture();f.context.issued=issuedToken();f.run('aiNewToken=issued; aiTokens=[aiTokenMetadata(issued)]; document.getElementById("aiTokenValue").value=issued.token; openAIInstall()');
 f.element('aiInstallDialog').close();assert.equal(f.run('aiNewToken.token'),issuedToken().token);assert.equal(f.run('aiTokens.length'),1);assert.equal(f.element('aiInstallConfig').value,'');assert.equal(f.element('aiInstallPrompt').value,'');assert.equal(f.element('aiInstallToken').value,'');
 f.run('switchTab("dashboard"); openAIInstall()');assert.ok(f.element('aiInstallConfig').value.includes(issuedToken().token));
 f.listeners.get('pagehide')();assert.equal(f.run('aiNewToken'),null);assert.equal(f.run('aiTokens.length'),1);assert.equal(f.element('aiTokenValue').value,'');assert.doesNotMatch(f.element('aiInstallConfig').value,/ep_[a-f0-9]{64}/);
});

test('late AI info, list, and create responses cannot repopulate a new auth session',async()=>{
 for(const operation of ['loadAIInfo()','loadAITokens()','createAIToken({preventDefault(){}})']) {
  const f=await aiFixture();let resolve;f.context.fetch=()=>new Promise(r=>resolve=r);
  const pending=f.run(operation);f.run('invalidateAuth(); authReady=true');
  resolve(jsonResponse(operation.startsWith('loadAIInfo') ? aiInfoFixture() : operation.startsWith('loadAITokens') ? {tokens:[issuedToken()]} : issuedToken()));await pending;
  assert.equal(f.run('aiInfo'),null);assert.equal(f.run('aiTokens.length'),0);assert.equal(f.run('aiNewToken'),null);assert.equal(f.element('aiTokenValue').value,'');assert.equal(f.element('aiNewToken').hidden,true);
 }
});

test('explicit clearing during creation discards the late secret but refreshes token metadata',async()=>{
 const f=await aiFixture();let resolveCreate;f.context.fetch=(path,options)=>options.method==='POST' ? new Promise(resolve=>resolveCreate=resolve) : Promise.resolve(jsonResponse({tokens:[issuedToken()]}));
 const pending=f.run('createAIToken({preventDefault(){}})');f.run('openAIInstall(); clearAISecret()');resolveCreate(jsonResponse(issuedToken()));await pending;
 assert.equal(f.run('aiNewToken'),null);assert.equal(f.element('aiTokenValue').value,'');assert.equal(f.run('aiTokens.length'),1);assert.equal(f.run('aiTokens[0].token'),undefined);
});

test('newer token list responses win and revoke requires confirmation',async()=>{
 const f=await aiFixture(),resolvers=[];f.context.fetch=()=>new Promise(resolve=>resolvers.push(resolve));
 const first=f.run('loadAITokens()'),second=f.run('loadAITokens()');resolvers[1](jsonResponse({tokens:[issuedToken()]}));await second;resolvers[0](jsonResponse({tokens:[]}));await first;assert.equal(f.run('aiTokens.length'),1);
 let deletedPath;f.context.confirm=()=>false;f.context.fetch=async(path,options)=>{if(options.method==='DELETE') deletedPath=path;return jsonResponse({tokens:[],deleted:true});};
 await f.run('revokeAIToken("token-1")');assert.equal(deletedPath,undefined);
 f.context.confirm=()=>true;f.context.issued=issuedToken();f.run('aiNewToken=issued; document.getElementById("aiTokenValue").value=issued.token');await f.run('revokeAIToken("token-1")');
 assert.equal(deletedPath,'/api/ai/tokens/token-1');assert.equal(f.run('aiTokens.length'),0);assert.equal(f.run('aiNewToken'),null);assert.equal(f.element('aiTokenValue').value,'');
});

test('tool counts come from the catalog and untrusted names, descriptions, and schemas are escaped',async()=>{
 const f=await aiFixture();assert.equal(f.element('aiToolCount').textContent,'· 3');assert.equal((f.element('aiScopeCounts').innerHTML.match(/ 1<\/span>/g)||[]).length,3);assert.match(f.element('aiToolsCatalog').innerHTML,/破坏性操作/);
 f.run('aiInfo.tools=[{name:"<script>bad</script>",description:"<img src=x>",scope:"read",inputSchema:{description:"</pre><script>bad</script>"}}]; renderAIInfo()');
 assert.equal(f.element('aiToolCount').textContent,'· 1');assert.doesNotMatch(f.element('aiToolsCatalog').innerHTML,/<script>|<img/);assert.match(f.element('aiToolsCatalog').innerHTML,/&lt;script&gt;/);
});

test('copy buttons use one command fallback path and report clipboard denial without losing config',async()=>{
 const f=await aiFixture(),copied=[];f.context.issued=issuedToken();f.run('aiNewToken=issued; openAIInstall()');
 assert.match(html,/id="aiCopyConfigBtn"[^>]*command="--copy-ai-config" commandfor="aiInstallConfig"/);
 assert.equal(f.listeners.has('command'),false);
 f.context.navigator.clipboard={writeText:async text=>copied.push(text)};
 f.listeners.get('click')({defaultPrevented:false,target:{closest:()=>({disabled:false,getAttribute:()=> '--copy-ai-config'})}});await settle();
 assert.equal(copied.length,1);assert.ok(copied[0].includes(issuedToken().token));
 f.context.navigator.clipboard={writeText:async()=>{throw new Error('denied');}};await f.run('copyAIArtifact("config")');
 assert.match(f.element('aiInstallStatus').textContent,/手动复制/);assert.ok(f.element('aiInstallConfig').value.includes(issuedToken().token));
});

test('clipboard fallback lives inside the modal and clears its temporary secret field',async()=>{
 const f=await aiFixture();f.context.issued=issuedToken();f.run('aiNewToken=issued; openAIInstall()');let selected;
 f.context.document.execCommand=()=>{selected=f.context.document.activeElement.value;return true;};await f.run('copyAIToken()');
 assert.equal(selected,'ep_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');assert.equal(f.element('aiInstallDialog').lastChild.value,'');assert.match(f.element('aiInstallStatus').textContent,/已复制令牌/);
});

const versionStatus=(overrides={})=>({current:'v3.3.0',commit:'0f4a2bd1234567',build_date:'2026-10-25T06:07:27Z',latest:'v3.4.0',update_available:true,release_url:'https://github.com/jasonwong1991/easy_proxies/releases/tag/v3.4.0',published_at:'2026-12-01T00:00:00Z',install:{mode:'config-dir',target:'/etc/easy_proxies/bin/easy_proxies',available:true,asset:'easy_proxies_v3.4.0_linux_amd64.tar.gz',rollback_available:false,restart_required:true},commands:['docker compose pull easy_proxies','docker compose up -d --force-recreate easy_proxies'],...overrides});
async function versionFixture() {
  const f=await fixture(); f.context.showToast=()=>{};
  // The bootstrap already requested the version once with the default fetch stub.
  f.run('versionInfo=null; versionRequest=null; authReady=true; renderVersionChip();');
  return f;
}

test('version chip shows the running version and a red dot only when an update exists',async()=>{
  assert.match(html,/id="versionChip"/); assert.match(html,/class="version-dot"/);
  const f=await versionFixture();
  f.context.fetch=async()=>jsonResponse(versionStatus());
  await f.run('loadVersionInfo(true)');
  assert.equal(f.element('versionValue').textContent,'v3.3.0'); assert.equal(f.element('versionDot').hidden,false);
  assert.match(f.element('versionState').textContent,/有新版本 v3\.4\.0/);
  f.context.fetch=async()=>jsonResponse(versionStatus({latest:'v3.3.0',update_available:false,install:{mode:'config-dir',available:false,reason:'当前已是最新版本',rollback_available:false}}));
  await f.run('loadVersionInfo(true)');
  assert.equal(f.element('versionDot').hidden,true); assert.match(f.element('versionState').textContent,/已是最新/);
  f.context.fetch=async()=>{throw new Error('offline');};
  await f.run('loadVersionInfo(true)');
  assert.equal(f.element('versionValue').textContent,'—'); assert.equal(f.element('versionDot').hidden,true);
});

test('update dialog uses native semantics, links only trusted releases and explains the install',async()=>{
  assert.match(html,/<dialog id="updateDialog"[^>]*aria-labelledby="updateDialogTitle"/);
  const dialog=html.match(/<dialog id="updateDialog"[\s\S]*?<\/dialog>/)[0];
  assert.doesNotMatch(dialog,/aria-modal|role="dialog"/); assert.match(dialog,/<form method="dialog"><button[^>]*autofocus/);
  const f=await versionFixture();
  f.context.fetch=async()=>jsonResponse(versionStatus());
  await f.run('loadVersionInfo(true)'); f.run('openUpdateDialog()');
  assert.equal(f.element('updateDialog').open,true);
  assert.equal(f.element('updateCurrent').textContent,'v3.3.0'); assert.equal(f.element('updateLatest').textContent,'v3.4.0');
  assert.equal(f.element('updateApplyBtn').disabled,false); assert.equal(f.element('updateRollbackBtn').hidden,true);
  assert.match(f.element('updateInstallHint').textContent,/SHA-256/);
  assert.equal(f.element('updateCommands').value,'docker compose pull easy_proxies\ndocker compose up -d --force-recreate easy_proxies');
  assert.equal(f.element('updateReleaseLink').hidden,false);
  f.run('versionInfo.release_url="javascript:alert(1)"; renderUpdateDialog()'); assert.equal(f.element('updateReleaseLink').hidden,true);
  f.run('versionInfo.install.available=false; versionInfo.install.reason="该版本未提供 linux/amd64 二进制资产"; renderUpdateDialog()');
  assert.equal(f.element('updateApplyBtn').disabled,true); assert.match(f.element('updateInstallHint').textContent,/未提供 linux\/amd64 二进制资产.*Docker 命令/);
  let prevented=false; f.listeners.get('keydown')({key:'Tab',preventDefault:()=>prevented=true}); assert.equal(prevented,false);
});

test('one-click update confirms, posts the verified install and polls until the process restarts',async()=>{
  const f=await versionFixture(); let path,payload;
  f.context.fetch=async(request,options)=>{
    if(options?.method==='POST') {path=request;payload=JSON.parse(options.body);return jsonResponse({instance_id:'before-restart',version:'v3.4.0',restarting:true});}
    return jsonResponse(versionStatus());
  };
  await f.run('loadVersionInfo(true)'); f.run('openUpdateDialog()');
  f.context.confirm=()=>false; await f.run('applyUpdate()'); assert.equal(payload,undefined);
  f.context.confirm=()=>true; await f.run('applyUpdate()');
  assert.equal(path,'/api/version/update'); assert.deepEqual(payload,{confirm:true});
  assert.match(f.element('updateStatus').textContent,/已安装 v3\.4\.0/);
  assert.equal(f.run('versionInfo'),null); assert.equal(f.element('versionDot').hidden,true); assert.equal(f.intervals.size,1);assert.equal(f.element('updateCheckBtn').disabled,true);
  f.run('invalidateAuth()'); assert.equal(f.intervals.size,0);
});

test('a failed update keeps the dialog usable and never polls for a restart',async()=>{
  const f=await versionFixture();
  f.context.fetch=async(request,options)=>options?.method==='POST'
    ? new Response('{"error":"SHA-256 校验失败，已丢弃下载内容并保留当前版本"}',{status:422,headers:{'Content-Type':'application/json'}})
    : jsonResponse(versionStatus());
  await f.run('loadVersionInfo(true)'); f.run('openUpdateDialog()');
  f.context.confirm=()=>true; await f.run('applyUpdate()');
  assert.match(f.element('updateStatus').textContent,/更新失败：SHA-256 校验失败/);
  assert.equal(f.intervals.size,0); assert.equal(f.element('updateApplyBtn').disabled,false);
});

test('rollback requires confirmation and appears only when a previous version exists',async()=>{
  const f=await versionFixture(); let payload;
  f.context.fetch=async(request,options)=>{
    if(options?.method==='POST') {payload=JSON.parse(options.body);return jsonResponse({instance_id:'before-rollback',rolled_back:true,restarting:true});}
    return jsonResponse(versionStatus({install:{mode:'config-dir',target:'/etc/easy_proxies/bin/easy_proxies',available:true,rollback_available:true}}));
  };
  await f.run('loadVersionInfo(true)'); f.run('openUpdateDialog()');
  assert.equal(f.element('updateRollbackBtn').hidden,false);
  f.context.confirm=()=>false; await f.run('rollbackUpdate()'); assert.equal(payload,undefined);
  f.context.confirm=()=>true; await f.run('rollbackUpdate()');
  assert.deepEqual(payload,{confirm:true}); assert.match(f.element('updateStatus').textContent,/已回退/); assert.equal(f.intervals.size,1);
  f.run('invalidateAuth()');
});

test('copying the Docker commands uses the modal clipboard path and reports denial',async()=>{
  const f=await versionFixture(),copied=[];
  f.context.fetch=async()=>jsonResponse(versionStatus());
  await f.run('loadVersionInfo(true)'); f.run('openUpdateDialog()');
  f.context.navigator.clipboard={writeText:async text=>copied.push(text)};
  await f.run('copyUpdateCommands()');
  assert.equal(copied.length,1); assert.match(copied[0],/docker compose pull easy_proxies/); assert.match(f.element('updateStatus').textContent,/已复制命令/);
  f.context.navigator.clipboard={writeText:async()=>{throw new Error('denied');}};
  await f.run('copyUpdateCommands()');
  assert.match(f.element('updateStatus').textContent,/denied/);
  f.element('updateDialog').close(); assert.equal(f.element('updateStatus').textContent,'');
});

test('auth invalidation clears the version chip and late responses cannot restore it',async()=>{
  const f=await versionFixture(); let resolve;
  f.context.fetch=()=>new Promise(done=>resolve=done);
  const pending=f.run('loadVersionInfo(true)');
  f.run('invalidateAuth(); authReady=true;');
  resolve(jsonResponse(versionStatus())); await pending;
  assert.equal(f.run('versionInfo'),null); assert.equal(f.element('versionValue').textContent,'—'); assert.equal(f.element('versionDot').hidden,true);
});

test('restart polling requires a new process and the expected running version',async()=>{
 const f=await versionFixture();let reloads=0;
 f.context.location.reload=()=>reloads++;
 f.run('waitForRestart("old-process","v4.0.1")');const tick=[...f.intervals.values()][0].fn;
 f.context.fetch=async()=>jsonResponse({instance_id:'old-process',version:'v4.0.1'});
 await tick();assert.equal(reloads,0);assert.equal(f.intervals.size,1);
 f.context.fetch=async()=>jsonResponse({instance_id:'new-process',version:'v4.0.0'});
 await tick();assert.equal(reloads,0);assert.equal(f.intervals.size,1);
 f.context.fetch=async()=>jsonResponse({instance_id:'new-process',version:'v4.0.1'});
 await tick();assert.equal(reloads,1);assert.equal(f.intervals.size,0);
});

test('rollback polling requires a new process rather than a version increase',async()=>{
 const f=await versionFixture();let reloads=0;
 f.context.location.reload=()=>reloads++;
 f.context.fetch=async()=>jsonResponse({instance_id:'after-rollback',version:'v3.3.0'});
 f.run('waitForRestart("before-rollback")');await [...f.intervals.values()][0].fn();
 assert.equal(reloads,1);assert.equal(f.intervals.size,0);
});

test('restart polling bounds concurrency and cancels a stale in-flight response',async()=>{
 const f=await versionFixture();let calls=0,resolve,reloads=0,signal;
 f.context.location.reload=()=>reloads++;
 f.context.fetch=(_,options)=>{calls++;signal=options.signal;return new Promise(done=>resolve=done);};
 f.run('waitForRestart("old-process","v4.0.1")');const tick=[...f.intervals.values()][0].fn;
 const pending=tick();await tick();assert.equal(calls,1);
 f.listeners.get('pagehide')();assert.equal(signal.aborted,true);assert.equal(f.intervals.size,0);
 resolve(jsonResponse({instance_id:'new-process',version:'v4.0.1'}));await pending;
 assert.equal(reloads,0);
});

test('restart polling reports unconfirmed results on deadline expiry',async()=>{
 const f=await versionFixture();let calls=0;
 f.context.fetch=async()=>{calls++;throw new Error('offline');};
 f.run('waitForRestart("old-process","v4.0.1")');const tick=[...f.intervals.values()][0].fn;
 await tick();assert.equal(f.intervals.size,1);
 f.run('restartPolling.deadline=0');await tick();
 assert.equal(calls,1);assert.equal(f.intervals.size,0);assert.match(f.element('updateStatus').textContent,/未能.*确认重启结果/);
});

test('late update and rollback responses cannot restart polling after logout',async()=>{
 for(const action of ['applyUpdate()','rollbackUpdate()']) {
  const f=await versionFixture();let resolve;
  f.context.fetch=()=>new Promise(done=>resolve=done);
  const pending=f.run(action);f.run('invalidateAuth();authReady=true');
  resolve(jsonResponse({instance_id:'before',version:'v4.0.1',restarting:true}));await pending;
  assert.equal(f.intervals.size,0);assert.equal(f.run('versionInfo'),null);
 }
});
