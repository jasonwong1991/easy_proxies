// Optional real-browser smoke/performance test. All APIs are local fixtures;
// every external URL is blocked. Install Playwright, or set PLAYWRIGHT_MODULE.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFileSync } from 'node:fs';
const require=createRequire(import.meta.url);
const { chromium }=require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const browser=await chromium.launch({headless:true,...(process.env.CHROME_CHANNEL?{channel:process.env.CHROME_CHANNEL}:{})});
try {
 const page=await browser.newPage({viewport:{width:1440,height:950}});
 const errors=[]; page.on('pageerror',e=>errors.push(e.message));
 const nodes=Array.from({length:10000},(_,i)=>({tag:`node-${i}`,name:`Fixture ${i}`,uri:'http://fixture.invalid:1',port:24000+i,region:'us',initial_check_done:true,available:true,last_latency_ms:i%500+1,source:'inline',success_count:2,failure_count:1,timeline:Array.from({length:60},()=>({success:true,latency_ms:5}))}));
 let loggedIn=true,reloads=0,subWrites=0,subscriptionInterval='12h0m0s',aiTokenRecords=[],aiCreateBody=null;
 const aiToken='ep_'+'a'.repeat(64);
 const aiTools=['read','write','secrets'].map(scope=>({name:'fixture_'+scope,description:'Fixture '+scope,scope,destructive:scope==='write',inputSchema:{type:'object',properties:{}}}));
 await page.addInitScript(()=>{
  window.__trafficSources=[]; window.__hiddenFlag=false;
  Object.defineProperty(document,'hidden',{get:()=>window.__hiddenFlag});
  window.EventSource=class { constructor(url){this.url=url;this.closed=false;window.__trafficSources.push(this);}close(){this.closed=true;} };
 });
 await page.route('**/*',route=>{
  const request=route.request(),u=new URL(request.url());
  if(u.hostname!=='127.0.0.1') {
   if(u.hostname==='cdn.jsdelivr.net' && process.env.ECHARTS_FIXTURE) return route.fulfill({contentType:'application/javascript',body:readFileSync(process.env.ECHARTS_FIXTURE,'utf8')});
   return route.abort();
  }
  if(u.pathname==='/')return route.fulfill({contentType:'text/html',body:readFileSync('internal/monitor/assets/index.html','utf8')});
  if(u.pathname==='/api/auth') {
   if(request.method()==='POST') loggedIn=true;
   if(request.method()==='DELETE') loggedIn=false;
   return route.fulfill({json:{no_password:false,authenticated:loggedIn,message:'fixture'}});
  }
  if(!loggedIn)return route.fulfill({status:401,json:{error:'fixture login required'}});
  if(u.pathname==='/api/ai/info') return route.fulfill({json:{management_password_set:true,mcp_path:'/mcp',api_base:'/api/v1',openapi_path:'/api/v1/openapi.json',tools:aiTools}});
  if(u.pathname==='/api/ai/tokens') {
   if(request.method()==='POST') { aiCreateBody=request.postDataJSON();const token={id:'fixture-token',name:aiCreateBody.name,scopes:aiCreateBody.scopes,created_at:new Date().toISOString(),never_expires:aiCreateBody.expires_in_days===0,expires_at:aiCreateBody.expires_in_days===0?'0001-01-01T00:00:00Z':new Date(Date.now()+86400000).toISOString()};aiTokenRecords=[token];return route.fulfill({status:201,json:{...token,token:aiToken}}); }
   return route.fulfill({json:{tokens:aiTokenRecords}});
  }
  if(u.pathname==='/api/ai/tokens/fixture-token' && request.method()==='DELETE') {aiTokenRecords=[];return route.fulfill({json:{deleted:true}});}
  if(u.pathname==='/api/nodes'||u.pathname==='/api/nodes/config')return route.fulfill({json:{nodes,total_nodes:nodes.length}});
  if(u.pathname==='/api/debug')return route.fulfill({json:{nodes,total_calls:30000,total_success:20000,success_rate:66.7}});
  if(u.pathname==='/api/settings') {
   if(request.method()==='PUT') { loggedIn=false; return route.fulfill({json:{auth_changed:true,need_reload:true}}); }
   return route.fulfill({json:{mode:'pool',pool:{mode:'sequential'},listener:{address:'127.0.0.1',port:2323,username:'fixture',password:'fixture'},management:{password:'old-fixture'},sticky:{session_enabled:true}}});
  }
  if(u.pathname==='/api/subscription/config') { if(request.method()==='PUT') subWrites++; return route.fulfill({json:{enabled:false,interval:subscriptionInterval,subscriptions:[]}}); }
  if(u.pathname==='/api/reload') reloads++;
  if(u.pathname==='/api/logs') return route.fulfill({json:{logs:'local fixture logs'}});
  return route.fulfill({json:{}});
 });
 await page.goto('http://127.0.0.1:45454/'); await page.waitForSelector('#nodesTableBody tr');
 assert.equal(await page.locator('#nodesTableBody tr').count(),300);
 await page.selectOption('#nodeSort','latency');
 assert.match(await page.locator('#nodesTableBody tr').first().innerText(),/1ms/);
 let start=Date.now();await page.evaluate(()=>switchTab('manage'));await page.waitForSelector('#configNodesTableBody tr');const manageMs=Date.now()-start;
 assert.equal(await page.locator('#configNodesTableBody tr').count(),300);
 await page.fill('#configNodeSearch','Fixture 9999');assert.equal(await page.locator('#configNodesTableBody tr').count(),1);
 start=Date.now();await page.evaluate(()=>switchTab('debug'));await page.waitForSelector('#debugNodesTableBody tr');const debugMs=Date.now()-start;
 assert.equal(await page.locator('#debugNodesTableBody tr').count(),300);
 const domNodes=await page.locator('*').count(); assert.ok(domNodes<30000,`DOM nodes ${domNodes}`);
 if(process.env.ECHARTS_FIXTURE) {
  assert.equal(await page.evaluate(()=>successRateChartInst.getOption().series[0].data[0].value),66.7);
  await page.evaluate(()=>toggleTheme());assert.equal(await page.evaluate(()=>successRateChartInst.getOption().series[0].data[0].value),66.7);
 }
 await page.evaluate(()=>switchTab('dashboard'));
 await page.evaluate(()=>{ __trafficSources.at(-1).onerror(); invalidateAuth(); });
 const opened=await page.evaluate(()=>__trafficSources.length);await page.waitForTimeout(1300);assert.equal(await page.evaluate(()=>__trafficSources.length),opened);
 await page.evaluate(()=>{authReady=true;connectTrafficSSE();__hiddenFlag=true;document.dispatchEvent(new Event('visibilitychange'));});
 assert.equal(await page.evaluate(()=>trafficSource),null);
 await page.evaluate(()=>{__hiddenFlag=false;document.dispatchEvent(new Event('visibilitychange'));});
 if(process.env.ECHARTS_FIXTURE) {
  await page.evaluate(()=>{allNodesCache=[];updateDashboardCharts();});
  assert.equal(await page.evaluate(()=>regionChartInst.getOption().series[0].data.length),0);
  assert.equal(await page.evaluate(()=>latencyChartInst.getOption().series[0].data.length),0);
 }
 await page.evaluate(()=>switchTab('settings'));await page.waitForFunction(()=>settingsLoaded);
 assert.equal(await page.inputValue('#settingPoolMode'),'sequential');assert.equal(await page.inputValue('#settingSubInterval'),'12h');
 subscriptionInterval='1h30m0s';await page.evaluate(()=>loadSettingsPage());assert.equal(await page.inputValue('#settingSubInterval'),'1h30m0s');
 subscriptionInterval='12h0m0s';await page.evaluate(()=>loadSettingsPage());assert.equal(await page.inputValue('#settingSubInterval'),'12h');
 await page.fill('#settingMgmtPassword','new-fixture');await page.check('#settingSubEnabled');
 await page.evaluate(()=>handleSettingsSave({preventDefault(){},target:document.querySelector('#settingsTab form')}));
 assert.equal(await page.evaluate(()=>authReady),false);assert.equal(reloads,0);assert.equal(subWrites,0);assert.ok(await page.locator('#loginOverlay').evaluate(el=>el.classList.contains('show')));
 await page.fill('#password','new-fixture');await page.evaluate(()=>handleLogin({preventDefault(){},target:document.querySelector('#loginOverlay form')}));
 assert.equal(await page.evaluate(()=>authReady),true);assert.equal(await page.isChecked('#settingSubEnabled'),true);
 await page.click('.ai-connect-btn');await page.waitForSelector('#aiCreateTokenBtn:not([disabled])');
 assert.equal(await page.locator('#aiToolsCatalog .ai-tool').count(),3);
 assert.equal(await page.isChecked('#aiScopeWrite'),false);assert.equal(await page.isChecked('#aiScopeSecrets'),false);
 await page.evaluate(()=>{window.__aiCopies=[];navigator.clipboard.writeText=async text=>{window.__aiCopies.push(text);};});
 await page.click('#aiTab .page-heading button');
 assert.equal(JSON.parse(await page.inputValue('#aiInstallConfig')).mcpServers.easy_proxies.headers.Authorization,'Bearer <TOKEN>');
 await page.click('#aiCopyConfigBtn');await page.waitForFunction(()=>window.__aiCopies.length===1);
 assert.ok((await page.evaluate(()=>window.__aiCopies.at(-1))).includes('<TOKEN>'));
 await page.keyboard.press('Escape');
 await page.fill('#aiTokenName','Browser fixture');await page.selectOption('#aiTokenExpiry','0');await page.click('#aiCreateTokenBtn');
 await page.waitForFunction(()=>document.getElementById('aiTokenValue').value.startsWith('ep_'));
 assert.deepEqual(aiCreateBody.scopes,['read']);assert.equal(aiCreateBody.expires_in_days,0);assert.equal(await page.inputValue('#aiTokenValue'),aiToken);
 assert.match(await page.locator('#aiTokensBody').innerText(),/无限期/);assert.doesNotMatch(await page.locator('#aiTokensBody').innerText(),/已过期/);
 await page.evaluate(()=>loadAITokens());assert.equal(await page.inputValue('#aiTokenValue'),aiToken);
 await page.click('#aiTab .page-heading button');await page.waitForSelector('#aiInstallDialog[open]');
 const connection=JSON.parse(await page.inputValue('#aiInstallConfig')).mcpServers.easy_proxies;
 assert.equal(connection.headers.Authorization,'Bearer '+aiToken);assert.equal(connection.url,'http://127.0.0.1:45454/mcp');
 assert.ok((await page.inputValue('#aiInstallPrompt')).includes(aiToken));
 await page.click('#aiCopyPromptBtn');await page.waitForFunction(()=>window.__aiCopies.length===2);
 const copied=await page.evaluate(()=>window.__aiCopies.at(-1));assert.ok(copied.includes(aiToken));assert.ok(copied.includes(connection.url));assert.ok(!copied.includes('new-fixture'));
 await page.fill('#aiInstallToken','');assert.match(await page.inputValue('#aiInstallConfig'),/Bearer <TOKEN>/);
 await page.fill('#aiInstallToken','invalid');assert.equal(await page.locator('#aiCopyConfigBtn').isDisabled(),true);
 await page.fill('#aiInstallToken',aiToken);assert.equal(await page.locator('#aiCopyConfigBtn').isDisabled(),false);
 await page.keyboard.press('Escape');await page.waitForFunction(()=>!document.getElementById('aiInstallDialog').open && document.getElementById('aiInstallConfig').value==='');
 assert.equal(await page.inputValue('#aiTokenValue'),aiToken);
 assert.equal(await page.evaluate(()=>document.activeElement===document.querySelector('#aiTab .page-heading button')),true);
 await page.click('#aiTab .page-heading button');assert.ok((await page.inputValue('#aiInstallConfig')).includes(aiToken));await page.keyboard.press('Escape');
 page.once('dialog',dialog=>dialog.accept());await page.click('[data-revoke-ai-token]');
 await page.waitForFunction(()=>document.getElementById('aiTokensBody').children.length===0);assert.equal(aiTokenRecords.length,0);
 for(const width of [375,768,1024,1440]) {
  await page.setViewportSize({width,height:950});
  for(const footerState of [{version:'—',stars:'-',update:false},{version:'v4.1.0',stars:'10000',update:true},{version:'v10.12.123',stars:'100000',update:true}]) {
   const footer=await page.evaluate(state=>{
    document.body.classList.add('nav-open');
    document.getElementById('versionValue').textContent=state.version;
    document.getElementById('githubStars').textContent=state.stars;
    document.getElementById('versionDot').hidden=!state.update;
    const parent=document.querySelector('.sidebar-footer').getBoundingClientRect();
    const version=document.getElementById('versionChip').getBoundingClientRect();
    const github=document.querySelector('.stars-chip').getBoundingClientRect();
    const contentCenter=el=>{const kids=[...el.children].filter(k=>!k.hidden&&getComputedStyle(k).position!=='absolute'&&k.getBoundingClientRect().width>1).map(k=>k.getBoundingClientRect());return (Math.min(...kids.map(r=>r.left))+Math.max(...kids.map(r=>r.right)))/2;};
    return {center:parent.x+parent.width/2,versionCenter:contentCenter(document.getElementById('versionChip')),githubCenter:contentCenter(document.querySelector('.stars-chip')),sameWidth:Math.abs(version.width-github.width)<=1,stacked:github.top>=version.bottom,left:Math.min(version.left,github.left)-parent.left,right:parent.right-Math.max(version.right,github.right)};
   },footerState);
   assert.ok(Math.abs(footer.versionCenter-footer.center)<=1.5,`version not centered at ${width}: ${JSON.stringify(footer)}`);
   assert.ok(Math.abs(footer.githubCenter-footer.center)<=1.5,`GitHub not centered at ${width}: ${JSON.stringify(footer)}`);
   assert.ok(footer.sameWidth,`footer controls differ in width at ${width}`);
   assert.ok(footer.stacked,`footer controls not stacked at ${width}`);
   assert.ok(footer.left>=0 && footer.right>=0,`footer overflow at ${width}`);
  }
  await page.evaluate(()=>toggleSidebar(false));
  for(const tab of ['manage','ai']) {
   await page.evaluate(name=>switchTab(name),tab);
   assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),`${tab} overflow at ${width}`);
  }
  await page.click('#aiTab .page-heading button');
  assert.ok(await page.locator('#aiInstallDialog').evaluate(el=>el.getBoundingClientRect().width<=innerWidth),`dialog overflow at ${width}`);
  await page.keyboard.press('Escape');
 }
 await page.evaluate(()=>logout());assert.equal(await page.evaluate(()=>authReady),false);assert.equal(await page.evaluate(()=>trafficSource),null);
 assert.equal(await page.inputValue('#settingMgmtPassword'),''); assert.equal(await page.inputValue('#settingListenerPass'),''); assert.equal(await page.locator('#configNodesTableBody tr').count(),0);
 const httpPage=await browser.newPage({viewport:{width:1280,height:900}});
 httpPage.on('pageerror',e=>errors.push(e.message));
 let httpCreateBody=null,httpCreateFails=true;
 const httpRuntime={instance_id:'http-before',version:'v4.0.0'};
 await httpPage.route('**/*',route=>{
  const request=route.request(),u=new URL(request.url());
  if(u.origin!=='http://203.0.113.10:9091') return route.abort();
  if(u.pathname==='/') return route.fulfill({contentType:'text/html',body:readFileSync('internal/monitor/assets/index.html','utf8')});
  if(u.pathname==='/api/auth') return route.fulfill({json:{no_password:false,authenticated:true,...httpRuntime}});
  if(u.pathname==='/api/version') return route.fulfill({json:{instance_id:httpRuntime.instance_id,current:httpRuntime.version,latest:'v4.0.1',update_available:httpRuntime.version!=='v4.0.1',install:{available:true,asset:'fixture.tar.gz',target:'/fixture',rollback_available:true},commands:[]}});
  if(u.pathname==='/api/version/update') return route.fulfill({json:{instance_id:httpRuntime.instance_id,version:'v4.0.1',restarting:true}});
  if(u.pathname==='/api/ai/info') return route.fulfill({json:{management_password_set:true,mcp_path:'/mcp',tools:aiTools}});
  if(u.pathname==='/api/ai/tokens') {
   if(request.method()==='POST') {
    httpCreateBody=request.postDataJSON();
    if(httpCreateFails) return route.fulfill({status:503,json:{error:'fixture storage unavailable'}});
    return route.fulfill({status:201,json:{id:'http-fixture',name:httpCreateBody.name,scopes:httpCreateBody.scopes,token:aiToken,never_expires:true,expires_at:'0001-01-01T00:00:00Z'}});
   }
   return route.fulfill({json:{tokens:[]}});
  }
  return route.fulfill({json:{nodes:[]}});
 });
 await httpPage.goto('http://203.0.113.10:9091/');
 await httpPage.click('.ai-connect-btn');await httpPage.waitForSelector('#aiCreateTokenBtn:not([disabled])');
 assert.equal(await httpPage.evaluate(()=>isSecureContext),false);
 assert.equal(await httpPage.locator('#aiTransportWarning').isVisible(),true);
 await httpPage.fill('#aiTokenName','HTTP browser fixture');await httpPage.selectOption('#aiTokenExpiry','0');
 await httpPage.check('#aiScopeWrite');await httpPage.check('#aiScopeSecrets');await httpPage.click('#aiCreateTokenBtn');
 await httpPage.waitForSelector('#aiTokenError:not([hidden])');
 assert.match(await httpPage.locator('#aiTokenError').innerText(),/fixture storage unavailable/);
 assert.equal(await httpPage.locator('#aiCreateTokenBtn').isEnabled(),true);
 httpCreateFails=false;await httpPage.click('#aiCreateTokenBtn');
 await httpPage.waitForFunction(()=>document.getElementById('aiTokenValue').value.startsWith('ep_'));
 assert.deepEqual(httpCreateBody,{name:'HTTP browser fixture',scopes:['read','write','secrets'],expires_in_days:0});
 await httpPage.evaluate(()=>{
  window.__httpCopies=[];
  const original=document.execCommand.bind(document);
  document.execCommand=(command,...args)=>{
   const value=document.activeElement.value,ok=original(command,...args);
   if(command==='copy') window.__httpCopies.push({value,ok});
   return ok;
  };
 });
 await httpPage.click('#aiNewToken button');
 await httpPage.waitForFunction(()=>window.__httpCopies.length===1);
 await httpPage.click('#aiTab .page-heading button');
 await httpPage.click('#aiCopyConfigBtn');await httpPage.waitForFunction(()=>window.__httpCopies.length===2);
 await httpPage.click('#aiCopyPromptBtn');await httpPage.waitForFunction(()=>window.__httpCopies.length===3);
 const httpCopies=await httpPage.evaluate(()=>window.__httpCopies);
 assert.ok(httpCopies.every(copy=>copy.ok));assert.equal(httpCopies[0].value,aiToken);
 for(const copy of httpCopies.slice(1)) {assert.ok(copy.value.includes('http://203.0.113.10:9091/mcp'));assert.ok(copy.value.includes(aiToken));}
 assert.doesNotMatch(httpCopies[2].value,/请停止|HTTP 仅允许/);
 await httpPage.keyboard.press('Escape');
 await httpPage.click('#versionChip');
 httpPage.once('dialog',dialog=>dialog.accept());await httpPage.click('#updateApplyBtn');
 await httpPage.waitForFunction(()=>restartPolling!==null);
 assert.equal(await httpPage.locator('#updateCheckBtn').isDisabled(),true);
 await httpPage.waitForTimeout(2200);assert.equal(await httpPage.evaluate(()=>restartPolling!==null),true);
 httpRuntime.instance_id='http-after';
 await httpPage.waitForTimeout(2200);assert.equal(await httpPage.evaluate(()=>restartPolling!==null),true);
 httpRuntime.version='v4.0.1';
 await httpPage.waitForFunction(()=>authReady && restartPolling===null && versionInfo?.current==='v4.0.1');
 await httpPage.close();
 assert.deepEqual(errors,[]);
 console.log(JSON.stringify({fixtureNodes:10000,manageRows:300,debugRows:300,manageMs,debugMs,domNodes,baselineDOM:826022,domReduction:(100-domNodes/826022*100).toFixed(1)+'%',viewports:[375,768,1024,1440],authChange:'no dependent writes after session revocation',remoteHTTP:{creation:true,allScopes:true,errorRetry:true,copies:3},errors}));
} finally { await browser.close(); }
