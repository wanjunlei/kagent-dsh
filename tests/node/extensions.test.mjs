import test from 'node:test';
import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {spawn} from 'node:child_process';
import {createInterface} from 'node:readline';
import {mkdtempSync,writeFileSync,readFileSync,rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join,resolve} from 'node:path';
import {once} from 'node:events';
import {modelFetch} from '../../runtime/modules/model/policy.mjs';

test('model parameters are confined to configured model origin and preserve explicit zero',async()=>{
  const seen=[];
  const transport=async req=>{seen.push(req);return new Response('{}',{headers:{'content-type':'application/json'}});};
  const send=modelFetch(transport,{endpoint:'https://model.example/v1',request:{top_p:0,max_completion_tokens:123,frequency_penalty:0,seed:9}});
  await send('https://model.example/v1/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({model:'test',max_tokens:4})});
  const applied=await seen[0].json();assert.equal(applied.top_p,0);assert.equal(applied.max_completion_tokens,123);assert.ok(!('max_tokens'in applied));assert.equal(applied.frequency_penalty,0);assert.equal(applied.seed,9);
  await send('https://tools.example/mcp',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({model:'test'})});
  assert.deepEqual(await seen[1].json(),{model:'test'});
});

test('non-streaming model response retains tools and usage through stream conversion',async()=>{
  let body;
  const send=modelFetch(async req=>{body=await req.json();return Response.json({id:'x',model:'code',choices:[{index:0,message:{role:'assistant',tool_calls:[{id:'c',type:'function',function:{name:'echo',arguments:'{}'}}]},finish_reason:'tool_calls'}],usage:{prompt_tokens:10,completion_tokens:2}});},{endpoint:'https://model.example/v1',nonStreaming:true});
  const result=await send('https://model.example/v1/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({model:'code',stream:true,stream_options:{include_usage:true}})});
  assert.equal(body.stream,false);assert.ok(!body.stream_options);
  const text=await result.text();assert.match(text,/"tool_calls"/);assert.match(text,/"index":0/);assert.match(text,/"prompt_tokens":10/);assert.match(text,/\[DONE\]/);
});

test('model request timeout aborts actual upstream I/O',async()=>{
  const server=createServer((_req,res)=>{setTimeout(()=>res.end('{}'),1000);});
  server.listen(0,'127.0.0.1');await once(server,'listening');
  const endpoint='http://127.0.0.1:'+server.address().port+'/v1';
  try{
    const send=modelFetch(fetch,{endpoint,timeoutMs:50});
    const start=Date.now();
    await assert.rejects(()=>send(endpoint+'/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"test"}'}));
    assert.ok(Date.now()-start<700);
  }finally{server.closeAllConnections();server.close();}
});

function tools(){return ['echo','hidden'].map(name=>({name,description:name,inputSchema:{type:'object',properties:{value:{type:'string'}}}}));}
function result(f){
  if(f.method==='initialize')return {protocolVersion:f.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'fixture',version:'1'}};
  if(f.method==='tools/list')return {tools:tools()};
  if(f.method==='tools/call')return {content:[{type:'text',text:f.params.arguments?.value??'empty'}]};
  return {};
}
async function fixture(legacy,slowRead=false){
  let sse,called=0,streamClosedAfter;
  const server=createServer(async(req,res)=>{
    if(req.method==='GET'&&req.url==='/sse') {res.writeHead(200,{'content-type':'text/event-stream'});sse=res;res.write('event: endpoint\ndata: /messages\n\n');return;}
    if(req.method==='GET'){res.writeHead(405);res.end();return;}
    if(req.method==='DELETE'){res.writeHead(200);res.end();return;}
    let raw='';for await(const chunk of req)raw+=chunk;
    const f=JSON.parse(raw);
    assert.equal(req.headers['x-bridge-test'],'pass');
    if(f.method==='tools/call')called++;
    if(f.id===undefined){res.writeHead(202);res.end();return;}
    const response={jsonrpc:'2.0',id:f.id,result:result(f)};
    if(slowRead&&f.method==='tools/call'){
      const start=Date.now();res.on('close',()=>{streamClosedAfter=Date.now()-start;});
      res.writeHead(200,{'content-type':'text/event-stream'});res.write(': open\n\n');
      const timer=setTimeout(()=>{if(!res.destroyed)res.end('data: '+JSON.stringify(response)+'\n\n');},1000);timer.unref();return;
    }
    if(legacy){sse.write('event: message\ndata: '+JSON.stringify(response)+'\n\n');res.writeHead(202);res.end();}
    else {res.writeHead(200,{'content-type':'application/json'});res.end(JSON.stringify(response));}
  });
  server.listen(0,'127.0.0.1');await once(server,'listening');
  return {url:'http://127.0.0.1:'+server.address().port+(legacy?'/sse':'/mcp'),get called(){return called;},get streamClosedAfter(){return streamClosedAfter;},close(){sse?.end();server.closeAllConnections();server.close();}};
}
async function bridge(spec,run){
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-test-'));
  const file=join(dir,'spec.json');writeFileSync(file,JSON.stringify(spec));
  const child=spawn(process.execPath,[resolve('runtime/helpers/mcp-bridge.mjs'),file],{stdio:['pipe','pipe','pipe']});
  let stderr='';child.stderr.on('data',d=>stderr+=d);
  const pending=new Map();let id=0;
  createInterface({input:child.stdout}).on('line',line=>{const v=JSON.parse(line);pending.get(v.id)?.(v);pending.delete(v.id);});
  const request=(method,params={})=>new Promise((resolve,reject)=>{const n=++id;const timer=setTimeout(()=>{pending.delete(n);reject(new Error('MCP timeout: '+stderr));},15000);pending.set(n,v=>{clearTimeout(timer);resolve(v);});child.stdin.write(JSON.stringify({jsonrpc:'2.0',id:n,method,params})+'\n');});
  try{
    assert.ok((await request('initialize',{protocolVersion:'2025-11-25',capabilities:{},clientInfo:{name:'test',version:'1'}})).result);
    await run(request,dir);
  }finally{child.stdin.end();const timer=setTimeout(()=>child.kill('SIGKILL'),3000);await once(child,'exit');clearTimeout(timer);rmSync(dir,{recursive:true,force:true});}
}
for(const legacy of [false,true])test('MCP '+(legacy?'legacy SSE':'Streamable HTTP')+' filters discovery and blocks direct hidden calls',async()=>{
  const upstream=await fixture(legacy);
  try{await bridge({type:legacy?'sse':'http',url:upstream.url,headers:[{name:'x-bridge-test',value:'pass'}],allowedTools:['echo']},async request=>{
    assert.deepEqual((await request('tools/list')).result.tools.map(t=>t.name),['echo']);
    assert.ok((await request('tools/call',{name:'hidden',arguments:{}})).error);
    assert.equal(upstream.called,0);
    assert.equal((await request('tools/call',{name:'echo',arguments:{value:'MCP_OK'}})).result.content[0].text,'MCP_OK');
    assert.equal(upstream.called,1);
  });}finally{upstream.close();}
});
test('stdio MCP honors working directory and enforces execution whitelist',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-cwd-'));const log=join(dir,'calls');
  try{await bridge({command:process.execPath,args:[resolve('tests/node/mcp-peer.mjs')],cwd:dir,env:[{name:'TEST_CALL_LOG',value:log}],allowedTools:['echo']},async request=>{
    await request('tools/list');
    assert.ok((await request('tools/call',{name:'hidden',arguments:{}})).error);
    const value=JSON.parse((await request('tools/call',{name:'echo',arguments:{value:'ok'}})).result.content[0].text);
    assert.equal(value.cwd,dir);assert.equal(value.value,'ok');assert.equal(readFileSync(log,'utf8'),'echo\n');
  });}finally{rmSync(dir,{recursive:true,force:true});}
});

test('MCP SSE read timeout aborts an upstream response stalled between events',async()=>{
  const upstream=await fixture(false,true);
  try{await bridge({type:'http',url:upstream.url,headers:[{name:'x-bridge-test',value:'pass'}],readTimeoutMs:100,timeoutMs:2000},async request=>{
    await request('tools/list');const start=Date.now();
    assert.ok((await request('tools/call',{name:'echo',arguments:{value:'slow'}})).error);
    assert.ok(upstream.streamClosedAfter<900,'read timeout did not close the stalled upstream socket');
    assert.equal(upstream.called,1,'transport recovery repeated a tool call');
    assert.ok(Date.now()-start<3000,'MCP request deadline was not enforced');
  });}finally{upstream.close();}
});
