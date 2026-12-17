import test from 'node:test';
import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {spawn} from 'node:child_process';
import {createInterface} from 'node:readline';
import {mkdtempSync,readFileSync,writeFileSync,rmSync,mkdirSync,readdirSync} from 'node:fs';
import {randomUUID} from 'node:crypto';
import {tmpdir} from 'node:os';
import {join,resolve} from 'node:path';
import {once} from 'node:events';
import {setTimeout as delay} from 'node:timers/promises';

const tool=(name,description=name)=>({name,description,inputSchema:{type:'object',properties:{value:{type:'string'}}}});
async function until(predicate){const end=Date.now()+10000;while(Date.now()<end){if(predicate())return;await delay(10);}assert.fail('Dynamic MCP condition timed out');}
function contentResult(f,state){
  const value=state.value??'before';
  // Positive TTLs prove that notifications invalidate both SDK cache layers.
  const result={ttlMs:600000};
  if(f.method==='resources/list')result.resources=[{uri:'test://'+value,name:value}];
  if(f.method==='resources/templates/list')result.resourceTemplates=[{uriTemplate:'test://'+value+'/{id}',name:value}];
  if(f.method==='prompts/list')result.prompts=[{name:value,description:value}];
  if(f.method==='resources/read')result.contents=[{uri:f.params.uri,text:value}];
  if(f.method==='prompts/get')result.messages=[{role:'user',content:{type:'text',text:value}}];
  return result;
}
async function fixture(type,dir,advertise=true,content=false){
  let state={tools:[tool('old'),tool('echo','before'),tool('hidden')],content,advertise},stream,changedDuring=false;
  const calls=[];
  const statePath=join(dir,'state.json'),log=join(dir,'upstream-calls');
  writeFileSync(statePath,JSON.stringify(state));
  function notify(){for(let i=0;i<(state.burst??1);i++)for(const kind of state.notices??['tools'])stream?.write('event: message\ndata: '+JSON.stringify({jsonrpc:'2.0',method:`notifications/${kind}/list_changed`})+'\n\n');}
  let server;const secondPage=Promise.withResolvers();
  if(type!=='stdio'){
    server=createServer(async(req,res)=>{
      if(req.method==='GET'){
        res.writeHead(200,{'content-type':'text/event-stream'});stream=res;
        if(type==='sse')res.write('event: endpoint\ndata: /messages\n\n');else res.write(': ready\n\n');return;
      }
      if(req.method==='DELETE'){res.end();return;}
      let raw='';for await(const chunk of req)raw+=chunk;
      const f=JSON.parse(raw);if(f.id===undefined){res.writeHead(202);res.end();return;}
      let result;
      if(f.method==='initialize')result={protocolVersion:f.params.protocolVersion,capabilities:{tools:advertise?{listChanged:true}:{},...(content?{resources:{listChanged:advertise,subscribe:true},prompts:{listChanged:advertise}}:{})},serverInfo:{name:'dynamic-http',version:'1'}};
      else if(f.method==='tools/list'){
        if(state.fail){const response={jsonrpc:'2.0',id:f.id,error:{code:-32603,message:'Discovery unavailable'}};
          if(type==='sse'){stream.write('data: '+JSON.stringify(response)+'\n\n');res.writeHead(202);res.end();}
          else{res.setHeader('content-type','application/json');res.end(JSON.stringify(response));}return;}
        if(state.midWalk&&!f.params?.cursor&&!changedDuring){changedDuring=true;notify();result={tools:[tool('partial')],nextCursor:'page2'};}
        else {if(state.midWalk&&f.params?.cursor)await secondPage.promise;result={tools:state.tools};}
      }else if(['resources/list','resources/templates/list','prompts/list','resources/read','prompts/get'].includes(f.method)){
        if(state.fail){const response={jsonrpc:'2.0',id:f.id,error:{code:-32603,message:'Discovery unavailable'}};if(type==='sse'){stream.write('data: '+JSON.stringify(response)+'\n\n');res.writeHead(202);res.end();}else{res.setHeader('content-type','application/json');res.end(JSON.stringify(response));}return;}
        if(state.midWalk&&!f.params?.cursor&&!changedDuring){changedDuring=true;notify();result={...contentResult(f,state),nextCursor:'page2'};}
        else{if(state.midWalk&&f.params?.cursor)await secondPage.promise;result=contentResult(f,state);}
      }else if(f.method==='tools/call'){calls.push(f.params.name);result={content:[{type:'text',text:f.params.name}]};}else result={};
      const response={jsonrpc:'2.0',id:f.id,result};
      if(type==='sse'){stream.write('event: message\ndata: '+JSON.stringify(response)+'\n\n');res.writeHead(202);res.end();}
      else{res.setHeader('content-type','application/json');res.end(JSON.stringify(response));}
    });server.listen(0,'127.0.0.1');await once(server,'listening');
  }
  return {
    spec:type==='stdio'?{command:process.execPath,args:[resolve('tests/node/dynamic-mcp-peer.mjs'),statePath,log]}:
      {type,url:'http://127.0.0.1:'+server.address().port+(type==='sse'?'/sse':'/mcp')},
    change(next){state={content,advertise,...next};writeFileSync(statePath,JSON.stringify(state));if(type!=='stdio')notify();},
    async ready(){if(type!=='stdio')await until(()=>stream);},
    get calls(){return type==='stdio'?(readFileSync(log,{encoding:'utf8',flag:'a+'})||'').trim().split('\n').filter(Boolean):calls;},
    releasePage(){secondPage.resolve();},
    close(){secondPage.resolve();stream?.end();server?.closeAllConnections();server?.close();}
  };
}
async function bridge(spec,dir){
  const specPath=join(dir,'spec.json');writeFileSync(specPath,JSON.stringify(spec));
  const child=spawn(process.execPath,[resolve('runtime/helpers/mcp-bridge.mjs'),specPath],{stdio:['pipe','pipe','pipe']});
  let stderr='',id=0;const pending=new Map(),notices=[];
  child.stderr.on('data',b=>stderr+=b);
  createInterface({input:child.stdout}).on('line',line=>{
    const frame=JSON.parse(line);if(frame.id===undefined)notices.push(frame);
    else{pending.get(frame.id)?.(frame);pending.delete(frame.id);}
  });
  function send(frame){child.stdin.write(JSON.stringify({jsonrpc:'2.0',...frame})+'\n');}
  function request(method,params={}){return new Promise((resolve,reject)=>{
    const n=++id,timer=setTimeout(()=>{pending.delete(n);reject(Error('MCP request timeout: '+stderr));},10000);
    pending.set(n,v=>{clearTimeout(timer);resolve(v);});send({id:n,method,params});
  });}
  const initialized=await request('initialize',{protocolVersion:'2025-11-25',capabilities:{},clientInfo:{name:'dynamic-test',version:'1'}});
  return {request,send,notices,initialized,get lastID(){return id;},async close(){child.stdin.end();const timer=setTimeout(()=>child.kill('SIGKILL'),2000);await once(child,'exit');clearTimeout(timer);}};
}

for(const type of ['http','sse','stdio'])test('dynamic tools '+type+': replace schema and approval identities, preserve allowlist and failures',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-dynamic-'));const upstream=await fixture(type,dir);
  let client;
  try{
    const identities=join(dir,'tools.json');
    client=await bridge({...upstream.spec,allowedTools:['old','echo','new'],approvalToolsPath:identities},dir);
    assert.equal(client.initialized.result.capabilities.tools.listChanged,true);
    await upstream.ready();
    assert.deepEqual((await client.request('tools/list')).result.tools.map(t=>t.name),['old','echo']);
    const echo=tool('echo','after');echo.inputSchema.properties.revision={type:'integer'};
    upstream.change({tools:[tool('new'),echo,tool('hidden')],burst:4});
    // Initialization gates outbound notifications, including early changes.
    await delay(80);assert.equal(client.notices.length,0);
    client.send({method:'notifications/initialized'});
    await until(()=>client.notices.length>0);
    assert.equal(client.notices.at(-1).method,'notifications/tools/list_changed');
    const changed=await client.request('tools/list');
    assert.deepEqual(changed.result.tools.map(t=>t.name),['new','echo']);
    assert.equal(changed.result.tools[1].description,'after');
    assert.equal(changed.result.tools[1].inputSchema.properties.revision.type,'integer');
    assert.deepEqual(JSON.parse(readFileSync(identities)),['new','echo']);
    assert.ok((await client.request('tools/call',{name:'hidden',arguments:{}})).error);
    assert.deepEqual(upstream.calls,[]);
    assert.ok((await client.request('tools/call',{name:'new',arguments:{value:'ok'}})).result);
    assert.deepEqual(upstream.calls,['new']);
    const before=client.notices.length;
    upstream.change({fail:true,tools:[]});await until(()=>client.notices.length>before);
    assert.ok((await client.request('tools/list')).error);
    assert.deepEqual(JSON.parse(readFileSync(identities)),['new','echo']);
    let noticeCount=client.notices.length;upstream.change({tools:[tool('echo'),tool('echo')]});
    await until(()=>client.notices.length>noticeCount);
    assert.ok((await client.request('tools/list')).error);
    assert.deepEqual(JSON.parse(readFileSync(identities)),['new','echo']);
    noticeCount=client.notices.length;upstream.change({tools:[]});await until(()=>client.notices.length>noticeCount);
    assert.deepEqual((await client.request('tools/list')).result.tools,[]);
    assert.deepEqual(JSON.parse(readFileSync(identities)),[]);
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('overlapping paginated discovery does not publish partial approval identities',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-pages-'));const upstream=await fixture('http',dir);let client;
  try{
    const path=join(dir,'tools.json');client=await bridge({...upstream.spec,approvalToolsPath:path},dir);
    client.send({method:'notifications/initialized'});await upstream.ready();
    await client.request('tools/list');const previous=JSON.parse(readFileSync(path));
    upstream.change({tools:[tool('new')],midWalk:true});
    await until(()=>client.notices.length>0);
    const stale=client.request('tools/list');await until(()=>client.notices.length>=2);upstream.releasePage();
    assert.ok((await stale).error);
    assert.deepEqual(JSON.parse(readFileSync(path)),previous);
    assert.deepEqual((await client.request('tools/list')).result.tools.map(t=>t.name),['new']);
    assert.deepEqual(JSON.parse(readFileSync(path)),['new']);
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('static upstream does not advertise or forward dynamic capability',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-static-'));const upstream=await fixture('http',dir,false);let client;
  try{
    client=await bridge(upstream.spec,dir);client.send({method:'notifications/initialized'});await upstream.ready();
    assert.equal(client.initialized.result.capabilities.tools.listChanged,undefined);
    upstream.change({tools:[tool('new')]});await delay(80);assert.equal(client.notices.length,0);
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('new dynamic tool still waits for exact approval and cancellation never calls upstream',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-protected-'));const upstream=await fixture('http',dir);let client;
  try{
    const root=join(dir,'approval'),segment=randomUUID();mkdirSync(root);mkdirSync(join(root,segment));
    writeFileSync(join(root,'active.json'),JSON.stringify({segment}));
    client=await bridge({...upstream.spec,name:'protected',allowedTools:['new'],requireApproval:true,approvalRoot:root},dir);
    client.send({method:'notifications/initialized'});await upstream.ready();await client.request('tools/list');
    upstream.change({tools:[tool('new'),tool('hidden')]});await until(()=>client.notices.length>0);
    assert.deepEqual((await client.request('tools/list')).result.tools.map(t=>t.name),['new']);
    const pending=client.request('tools/call',{name:'new',arguments:{value:'exact-operation'}});const callID=client.lastID;
    await until(()=>readdirSync(join(root,segment)).some(p=>p.endsWith('.json')));
    const paths=readdirSync(join(root,segment)).filter(p=>p.endsWith('.json'));assert.equal(paths.length,1);
    const job=JSON.parse(readFileSync(join(root,segment,paths[0])));
    assert.equal(job.tool,'new');assert.deepEqual(job.arguments,{value:'exact-operation'});assert.deepEqual(upstream.calls,[]);
    client.send({method:'notifications/cancelled',params:{requestId:callID}});
    assert.ok((await pending).error);assert.deepEqual(upstream.calls,[]);
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

for(const type of ['http','sse','stdio'])test('dynamic resources/prompts '+type+': init gate, cache invalidation and explicit reads',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-content-'));const upstream=await fixture(type,dir,true,true);let client;
  try{
    client=await bridge(upstream.spec,dir);await upstream.ready();
    assert.deepEqual(client.initialized.result.capabilities.resources,{listChanged:true});
    assert.deepEqual(client.initialized.result.capabilities.prompts,{listChanged:true});
    const checks=[['resources/list','resources'],['resources/templates/list','resourceTemplates'],['prompts/list','prompts']];
    for(const [method,key] of checks)assert.equal((await client.request(method)).result[key][0].name,'before');
    upstream.change({tools:[],value:'after',notices:['resources','prompts'],burst:3});
    await delay(100);assert.equal(client.notices.length,0);
    client.send({method:'notifications/initialized'});
    await until(()=>new Set(client.notices.map(f=>f.method)).size===2);
    assert.deepEqual([...new Set(client.notices.map(f=>f.method))].sort(),['notifications/prompts/list_changed','notifications/resources/list_changed']);
    for(const [method,key] of checks)assert.equal((await client.request(method)).result[key][0].name,'after');
    assert.equal((await client.request('resources/read',{uri:'test://after'})).result.contents[0].text,'after');
    assert.equal((await client.request('prompts/get',{name:'after'})).result.messages[0].content.text,'after');
    assert.equal((await client.request('resources/subscribe',{uri:'test://after'})).error.code,-32601);
    assert.equal((await client.request('resources/unsubscribe',{uri:'test://after'})).error.code,-32601);
    const count=client.notices.length;upstream.change({tools:[],fail:true,notices:['resources','prompts']});
    await until(()=>client.notices.length>count);
    for(const [method] of checks)assert.ok((await client.request(method)).error);
    const before=client.notices.length;upstream.change({tools:[],value:'recovered',notices:['resources','prompts']});
    await until(()=>client.notices.length>before);
    for(const [method,key] of checks)assert.equal((await client.request(method)).result[key][0].name,'recovered');
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('static resources/prompts advertise no notifications or subscriptions',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-content-static-'));const upstream=await fixture('http',dir,false,true);let client;
  try{
    client=await bridge(upstream.spec,dir);await upstream.ready();client.send({method:'notifications/initialized'});
    assert.deepEqual(client.initialized.result.capabilities.resources,{});assert.deepEqual(client.initialized.result.capabilities.prompts,{});
    upstream.change({tools:[],value:'after',notices:['resources','prompts']});await delay(100);assert.deepEqual(client.notices,[]);
    assert.equal((await client.request('resources/list')).result.resources[0].name,'after');
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('resource list change during pagination refuses inconsistent aggregate',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-content-pages-'));const upstream=await fixture('http',dir,true,true);let client;
  try{
    client=await bridge(upstream.spec,dir);await upstream.ready();client.send({method:'notifications/initialized'});
    assert.equal((await client.request('resources/list')).result.resources[0].name,'before');
    upstream.change({tools:[],value:'after',notices:['resources'],midWalk:true});await until(()=>client.notices.length===1);
    const stale=client.request('resources/list');await until(()=>client.notices.length===2);upstream.releasePage();
    assert.ok((await stale).error);
    assert.equal((await client.request('resources/list')).result.resources[0].name,'after');
  }finally{await client?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
