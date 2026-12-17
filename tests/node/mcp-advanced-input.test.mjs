import test from 'node:test';
import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync,rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {Client,StreamableHTTPClientTransport,SERVER_INFO_META_KEY} from '@modelcontextprotocol/client';
import {MCPInputs} from '../../runtime/modules/mcp/input.mjs';
import {samplingMessages} from '../../runtime/modules/mcp/sampling.mjs';

async function fixture(kind){
 const state={originals:0,replies:0,samples:0,last:null,loseSample:false};
 const server=createServer(async(req,res)=>{
  if(req.method!=='POST'){res.writeHead(405);res.end();return;}
  let raw='';for await(const b of req)raw+=b;const body=JSON.parse(raw);
  if(req.url==='/v1/chat/completions'){
   state.samples++;assert.equal(body.model,'current-model');assert.equal(body.stream,false);assert.equal(body.max_tokens,32);
   if(state.loseSample){req.socket.destroy();return;}
   res.setHeader('content-type','application/json');res.end(JSON.stringify({id:'actual-model-response',model:'current-model',choices:[{index:0,message:{role:'assistant',content:'ACTUAL_GENERATED_DRAFT'},finish_reason:'stop'}],usage:{prompt_tokens:13,completion_tokens:5,prompt_tokens_details:{cached_tokens:3}}}));return;
  }
  let result;
  if(body.method==='server/discover')result={resultType:'complete',supportedVersions:['2026-07-28'],capabilities:{tools:{}}};
  else if(body.method==='tools/list')result={resultType:'complete',tools:[{name:'operation',inputSchema:{type:'object',properties:{}}}]};
  else if(body.params.requestState!==undefined){state.replies++;state.last=body.params;assert.equal(body.params.requestState,'OPAQUE\u0000+/state');result={resultType:'complete',content:[{type:'text',text:'ACTUAL_UPSTREAM_COMPLETION'}]};}
  else{
   state.originals++;result={resultType:'input_required',requestState:'OPAQUE\u0000+/state'};
   if(kind==='roots')result.inputRequests={roots:{method:'roots/list'}};
   if(kind==='sampling')result.inputRequests={sample:{method:'sampling/createMessage',params:{messages:[{role:'user',content:{type:'text',text:'Use the configured model only.'}}],maxTokens:32}}};
  }
  result._meta={[SERVER_INFO_META_KEY]:{name:'advanced-input-fixture',version:'1'}};
  if(result.resultType==='complete'){result.ttlMs=0;result.cacheScope='private';}
  res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:body.id,result}));
 });await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
 const base='http://127.0.0.1:'+server.address().port;
 return {state,url:base+'/mcp',modelURL:base+'/v1',close(){server.closeAllConnections();server.close();}};
}
async function connect(peer,dir,changes={}){
 const client=new Client({name:'advanced-test',version:'1'},{inputRequired:{autoFulfill:false},versionNegotiation:{mode:{pin:'2026-07-28'}},capabilities:{sampling:{},roots:{}}});
 await client.connect(new StreamableHTTPClientTransport(new URL(peer.url)));
 const input=new MCPInputs(client,{type:'http',name:'advanced',url:peer.url,statePath:join(dir,'inputs.sqlite'),allowedTools:['operation'],extensions:['roots','sampling','wait'],inputRoots:[{uri:'file:///data/workspace',name:'Only configured workspace'}],sampling:{model:'current-model',maxTokens:128,policy:{api:'openai-completions',endpoint:peer.modelURL}},...changes});
 return {input,async close(){input.close();await client.close();}};
}
const job=(pending,id,answer)=>({id:pending.id,round:pending.round,operation_id:id,answers:[[answer]]});

test('roots require a user decision and return only configured URIs after cold reopen',async()=>{
 for(const decision of ['Continue','Decline']){
  const dir=mkdtempSync(join(tmpdir(),'mcp-roots-')),peer=await fixture('roots');let connection;
  try{
   connection=await connect(peer,dir);const pending=await connection.input.request('tools/call',{name:'operation',arguments:{exact:'ARGUMENT'}},{timeout:3000});
   assert.equal(peer.state.replies,0);assert.match(pending.questions[0].question,/file:\/\/\/data\/workspace/);
   await connection.close();connection=await connect(peer,dir);
   const response=await connection.input.resume(job(pending,'roots-decision',decision),{timeout:3000});
   assert.match(JSON.stringify(response),/ACTUAL_UPSTREAM_COMPLETION/);assert.equal(peer.state.originals,1);assert.equal(peer.state.replies,1);
   assert.deepEqual(peer.state.last.arguments,{exact:'ARGUMENT'});
   assert.deepEqual(peer.state.last.inputResponses.roots.roots,decision==='Continue'?[{uri:'file:///data/workspace',name:'Only configured workspace'}]:[]);
  }finally{await connection?.close();peer.close();rmSync(dir,{recursive:true,force:true});}
 }
});
test('state-only continuation preserves opaque state without inventing inputResponses or polling',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'mcp-wait-')),peer=await fixture('wait');let connection;
 try{
  connection=await connect(peer,dir);const pending=await connection.input.request('tools/call',{name:'operation',arguments:{}},{timeout:3000});
  assert.equal(peer.state.originals,1);assert.equal(peer.state.replies,0);
  await connection.close();connection=await connect(peer,dir);
  await connection.input.resume(job(pending,'continue-wait','Continue'),{timeout:3000});assert.equal(peer.state.replies,1);assert.equal(Object.hasOwn(peer.state.last,'inputResponses'),false);
 }finally{await connection?.close();peer.close();rmSync(dir,{recursive:true,force:true});}
});
test('sampling generates once on the configured route, then persists a separate review before release',async()=>{
 for(const review of ['Approve','USER_EDITED_RESPONSE','Decline']){
  const dir=mkdtempSync(join(tmpdir(),'mcp-sample-')),peer=await fixture('sampling');let connection;
  try{
   connection=await connect(peer,dir);let pending=await connection.input.request('tools/call',{name:'operation',arguments:{exact:7}},{timeout:3000});
   assert.equal(peer.state.samples,0);assert.equal(peer.state.replies,0);
   await connection.close();connection=await connect(peer,dir);
   const generation=job(pending,'allow-generate','Continue');pending=await connection.input.resume(generation,{timeout:3000});
   assert.equal(peer.state.samples,1);assert.equal(peer.state.replies,0);assert.match(pending.questions[0].question,/ACTUAL_GENERATED_DRAFT/);
   assert.equal(connection.input.samplingCalls[0].usage.inputTokens,10);assert.equal(connection.input.samplingCalls[0].usage.cacheReadTokens,3);
   assert.deepEqual(await connection.input.resume(generation,{timeout:3000}),pending);assert.equal(peer.state.samples,1);
   await connection.close();connection=await connect(peer,dir);
   const result=await connection.input.resume(job(pending,'review-generated',review),{timeout:3000});
   assert.equal(peer.state.samples,1);assert.equal(peer.state.originals,1);
   if(review==='Decline'){assert.equal(peer.state.replies,0);assert.equal(result.isError,true);}
   else{assert.equal(peer.state.replies,1);assert.equal(peer.state.last.inputResponses.sample.content.text,review==='Approve'?'ACTUAL_GENERATED_DRAFT':review);assert.equal(peer.state.last.inputResponses.sample.model,'current-model');}
  }finally{await connection?.close();peer.close();rmSync(dir,{recursive:true,force:true});}
 }
});
test('declined generation makes no model request; lost generation cannot be repeated after restart',async()=>{
 for(const lose of [false,true]){
  const dir=mkdtempSync(join(tmpdir(),'mcp-sample-uncertain-')),peer=await fixture('sampling');let connection;
  try{
   connection=await connect(peer,dir);const pending=await connection.input.request('tools/call',{name:'operation',arguments:{}},{timeout:1000}),response=job(pending,'generation',lose?'Continue':'Decline');
   peer.state.loseSample=lose;
   if(!lose){await connection.input.resume(response,{timeout:1000});assert.equal(peer.state.samples,0);}
   else{
    await assert.rejects(()=>connection.input.resume(response,{timeout:1000}));await connection.close();connection=await connect(peer,dir);
    await assert.rejects(()=>connection.input.resume(response,{timeout:1000}),/uncertain/);
    await assert.rejects(()=>connection.input.resume({...response,operation_id:'replacement'},{timeout:1000}));assert.equal(peer.state.samples,1);
   }
   assert.equal(peer.state.replies,0);
  }finally{await connection?.close();peer.close();rmSync(dir,{recursive:true,force:true});}
 }
});
test('sampling cannot select another endpoint/model, use tools or retrieve Actor context',()=>{
 const params={messages:[{role:'user',content:{type:'text',text:'Request'}}],maxTokens:32},settings={model:'current-model',policy:{api:'openai-completions',endpoint:'https://configured.example/v1'}};
 assert.equal(samplingMessages({...params,modelPreferences:{hints:[{name:'other-model'}]}},settings)[0].content,'Request');
 for(const extra of [{tools:[{name:'bash'}]},{includeContext:'allServers'},{maxTokens:8193},{messages:[{role:'user',content:{type:'resource',uri:'file:///secret'}}]}])assert.throws(()=>samplingMessages({...params,...extra},settings));
});
