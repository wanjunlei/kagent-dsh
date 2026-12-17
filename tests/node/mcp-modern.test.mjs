import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync,rmSync} from 'node:fs';
import {join} from 'node:path';
import {tmpdir} from 'node:os';
import {setTimeout as delay} from 'node:timers/promises';
import {SUBSCRIPTION_ID_META_KEY} from '@modelcontextprotocol/client';
import {fixture,connect} from './mcp-feature-fixture.mjs';
async function until(check){for(let i=0;i<200;i++){if(check())return;await delay(10);}assert.fail('Modern subscription condition timed out');}

test('modern discovery and filtered subscription stream work over the legacy upstream',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-modern-')),upstream=await fixture();let connection;
 try{
  connection=await connect(upstream,dir,{extensions:['prompts','resources','tasks','modern']},{versionNegotiation:{mode:{pin:'2026-07-28'}}});
  const {client}=connection;assert.equal(client.getProtocolEra(),'modern');
  assert.ok((await client.listTools()).tools.some(t=>t.name==='kagent_get_prompt'));
  const seen=[];client.setNotificationHandler('notifications/resources/updated',f=>seen.push(f));
  let toolNotices=0;client.setNotificationHandler('notifications/tools/list_changed',()=>toolNotices++);
  const subscription=await client.listen({resourcesListChanged:true,resourceSubscriptions:['test://same']});
  assert.deepEqual(subscription.honoredFilter,{resourcesListChanged:true,resourceSubscriptions:['test://same']});
  upstream.notify('notifications/tools/list_changed');upstream.change('after');await until(()=>seen.length===1);
  assert.equal(toolNotices,0);assert.equal(typeof seen[0].params._meta[SUBSCRIPTION_ID_META_KEY],'string');
  assert.equal((await client.readResource({uri:'test://same'})).contents[0].text,'after');
  await subscription.close();await client.listTools();
  await until(()=>upstream.calls.includes('resources/unsubscribe'));
  upstream.change('ignored');await delay(50);assert.equal(seen.length,1);
  await assert.rejects(client.subscribeResource({uri:'test://same'}));
 }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('overlapping modern URI listeners release only their own subscription lease',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-modern-leases-')),upstream=await fixture();let connection;
 try{
  connection=await connect(upstream,dir,{extensions:['resources','modern']},{versionNegotiation:{mode:{pin:'2026-07-28'}}});
  const {client}=connection,seen=[];client.setNotificationHandler('notifications/resources/updated',f=>seen.push(f.params._meta[SUBSCRIPTION_ID_META_KEY]));
  const first=await client.listen({resourceSubscriptions:['test://same']});
  upstream.change('one');await until(()=>seen.length===1);const firstID=seen[0];
  const second=await client.listen({resourceSubscriptions:['test://same']});
  assert.equal(upstream.calls.filter(m=>m==='resources/subscribe').length,1);
  upstream.change('two');await until(()=>seen.length===3);assert.equal(new Set(seen).size,2);
  await first.close();await client.listTools();assert.equal(upstream.calls.filter(m=>m==='resources/unsubscribe').length,0);
  upstream.change('three');await until(()=>seen.length>=4);assert.equal(seen.length,4);assert.notEqual(seen[3],firstID);
  await second.close();await until(()=>upstream.calls.filter(m=>m==='resources/unsubscribe').length===1);
 }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('legacy DSH-side resource subscription adapts to a modern upstream listen stream',async()=>{
 const {createServer}=await import('node:http');const {once}=await import('node:events');
 const {SERVER_INFO_META_KEY,PROTOCOL_VERSION_META_KEY}=await import('@modelcontextprotocol/client');
 const dir=mkdtempSync(join(tmpdir(),'dsh-modern-upstream-'));const listeners=new Map();let value='before',reads=0,opened=0,canceled=0;
 const server=createServer(async(req,res)=>{
  if(req.method!=='POST'){res.writeHead(405);res.end();return;}
  let raw='';for await(const b of req)raw+=b;const f=JSON.parse(raw);
  if(f.id===undefined){if(f.method==='notifications/cancelled'){canceled++;listeners.get(f.params.requestId)?.res.end();}res.writeHead(202);res.end();return;}
  if(f.method==='subscriptions/listen'){
   opened++;listeners.set(f.id,{res,filter:f.params.notifications});res.on('close',()=>listeners.delete(f.id));
   res.writeHead(200,{'content-type':'text/event-stream'});
   res.write('data: '+JSON.stringify({jsonrpc:'2.0',method:'notifications/subscriptions/acknowledged',params:{_meta:{[SUBSCRIPTION_ID_META_KEY]:f.id},notifications:f.params.notifications}})+'\n\n');return;
  }
  let result={};
  if(f.method==='server/discover')result={supportedVersions:['2026-07-28'],capabilities:{tools:{},resources:{subscribe:true},prompts:{}}};
  else if(f.method==='tools/list')result={tools:[]};
  else if(f.method==='resources/read'){reads++;result={contents:[{uri:f.params.uri,text:value}]};}
  else if(f.method==='prompts/get')result={messages:[{role:'user',content:{type:'text',text:'UPSTREAM_MODERN_PROMPT'}}]};
  else {res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,error:{code:-32601,message:'Method not supported'}}));return;}
  if(f.method!=='server/discover')assert.equal(f.params?._meta?.[PROTOCOL_VERSION_META_KEY]??req.headers['mcp-protocol-version'],'2026-07-28');
  result={...result,resultType:'complete',ttlMs:600000,cacheScope:'private',_meta:{[SERVER_INFO_META_KEY]:{name:'modern-upstream',version:'1'}}};
  res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,result}));
 });server.listen(0,'127.0.0.1');await once(server,'listening');let connection;
 try{
  connection=await connect({url:'http://127.0.0.1:'+server.address().port+'/mcp'},dir,{protocol:'2026-07-28',extensions:['prompts','resources','tasks']});
  const {client}=connection;assert.equal(client.getProtocolEra(),'legacy');
  const tools=(await client.listTools()).tools.map(t=>t.name);assert.ok(tools.includes('kagent_get_prompt'));assert.ok(!tools.includes('kagent_task_start'));
  assert.equal(JSON.parse((await client.callTool({name:'kagent_get_prompt',arguments:{name:'review'}})).content[0].text).messages[0].content.text,'UPSTREAM_MODERN_PROMPT');
  assert.equal((await client.readResource({uri:'test://same'})).contents[0].text,'before');await client.readResource({uri:'test://same'});assert.equal(reads,1);
  await client.callTool({name:'kagent_subscribe_resource',arguments:{uri:'test://same'}});assert.equal(opened,1);
  let notices=0;client.setNotificationHandler('notifications/resources/updated',()=>notices++);value='after';
  for(const [id,{res}] of listeners)res.write('data: '+JSON.stringify({jsonrpc:'2.0',method:'notifications/resources/updated',params:{uri:'test://same',_meta:{[SUBSCRIPTION_ID_META_KEY]:id}}})+'\n\n');
  await until(()=>notices===1);assert.equal((await client.readResource({uri:'test://same'})).contents[0].text,'after');assert.equal(reads,2);
  await client.callTool({name:'kagent_unsubscribe_resource',arguments:{uri:'test://same'}});await until(()=>canceled===1&&listeners.size===0);
 }finally{await connection?.close();for(const {res} of listeners.values())res.end();server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});
