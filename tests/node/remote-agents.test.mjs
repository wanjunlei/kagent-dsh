import test from 'node:test';import assert from 'node:assert/strict';import {createServer} from 'node:http';import {mkdtempSync,writeFileSync,rmSync} from 'node:fs';import {tmpdir} from 'node:os';import {join} from 'node:path';import {RemoteAgent} from '../../runtime/modules/agents/remote.mjs';
test('real A2A SDK persists task/context identity, queries, cancels, isolates and blocks uncertain sends',{skip:!process.env.DSH_EMBEDDING_TEST_EXECUTABLE},async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-a2a-'));let sends=0,gets=0,cancels=0,lost=0,base,previousContext='',lastContext='',isolate=false;
 const task=(id,state,context='real-remote-context')=>({id,contextId:context,status:{state},artifacts:[{artifactId:'actual-artifact',parts:[{text:'ACTUAL_A2A_RESULT'}]}]});
 const server=createServer(async(req,res)=>{
  assert.equal(req.headers['x-project'],'static');assert.equal(req.headers['x-kagent-source'],'agent');
  if(req.method==='GET'){res.setHeader('content-type','application/json');res.end(JSON.stringify({name:'fixture',version:'1',supportedInterfaces:[{url:base+'/rpc',protocolBinding:'JSONRPC',protocolVersion:'1.0'}],capabilities:{},defaultInputModes:['text/plain'],defaultOutputModes:['text/plain'],skills:[]}));return;}
  let raw='';for await(const b of req)raw+=b;const f=JSON.parse(raw);let result;
  if(f.method==='SendMessage'){
   sends++;const m=f.params.message,text=m.parts.map(p=>p.text??'').join('');lastContext=m.contextId??'';
   if(text==='lose response'){lost++;req.socket.destroy();return;}
   if(isolate)assert.equal(lastContext,'');
   else if(previousContext)assert.equal(lastContext,previousContext);
   previousContext='real-remote-context';result={task:task('owned-'+sends,'TASK_STATE_WORKING')};
  }else if(f.method==='GetTask'){gets++;result=task(f.params.id,'TASK_STATE_COMPLETED');}
  else if(f.method==='CancelTask'){cancels++;result=task(f.params.id,'TASK_STATE_CANCELED');}
  else throw new Error('Unknown wire method '+f.method);
  res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,result}));
 });await new Promise(r=>server.listen(0,'127.0.0.1',r));base='http://127.0.0.1:'+server.address().port;
 const settings={name:'remote',url:base,headers:{'x-project':'static'},isolateSessions:false,timeoutMs:1500,executable:process.env.DSH_EMBEDDING_TEST_EXECUTABLE,statePath:join(dir,'remote.sqlite')},path=join(dir,'spec.json');writeFileSync(path,JSON.stringify(settings));let remote;
 try{
  remote=new RemoteAgent(settings,path);const first=await remote.call({request:'do work',operation_id:'one'},'call-one','parent-context');assert.equal(first.status,'working');assert.equal(first.task_id,'owned-1');assert.equal(first.result,'ACTUAL_A2A_RESULT');remote.close();
  remote=new RemoteAgent(settings,path);assert.deepEqual(await remote.call({request:'do work',operation_id:'one'},'new-call','parent-context'),first);assert.equal(sends,1);
  const next=await remote.call({request:'continue work',operation_id:'two'},'call-two','parent-context');assert.equal(next.subagent_session_id,first.subagent_session_id);assert.equal(lastContext,previousContext);
  assert.equal((await remote.call({action:'get',task_id:first.task_id},'get','parent-context')).status,'completed');assert.equal((await remote.call({action:'cancel',task_id:next.task_id},'cancel','parent-context')).status,'canceled');
  await assert.rejects(()=>remote.call({action:'cancel',task_id:'someone-elses-task'},'bad','parent-context'),/not owned/);assert.equal(gets,1);assert.equal(cancels,1);
  await assert.rejects(()=>remote.call({request:'lose response',operation_id:'uncertain'},'lost','parent-context'),/uncertain/);remote.close();remote=new RemoteAgent(settings,path);
  await assert.rejects(()=>remote.call({request:'lose response',operation_id:'new-id'},'retry','parent-context'),/uncertain/);assert.equal(lost,1);
  isolate=true;const isolated={...settings,isolateSessions:true,statePath:join(dir,'isolated.sqlite')},isolatedPath=join(dir,'isolated.json');writeFileSync(isolatedPath,JSON.stringify(isolated));const another=new RemoteAgent(isolated,isolatedPath);
  try{await another.call({request:'new isolated',operation_id:'a'},'a','parent-context');await another.call({request:'another isolated',operation_id:'b'},'b','parent-context');}finally{another.close();}
 }finally{remote?.close();server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});
