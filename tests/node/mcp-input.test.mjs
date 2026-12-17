import test from 'node:test';import assert from 'node:assert/strict';import {mkdtempSync,rmSync} from 'node:fs';import {join} from 'node:path';import {tmpdir} from 'node:os';import {createServer} from 'node:http';
import {Client,StreamableHTTPClientTransport,SERVER_INFO_META_KEY} from '@modelcontextprotocol/client';import {MCPInputs,inputResponses} from '../../runtime/modules/mcp/input.mjs';
const elicitation={method:'elicitation/create',params:{mode:'form',message:'Provide exact settings',requestedSchema:{type:'object',additionalProperties:false,properties:{color:{type:'string',oneOf:[{const:'b',title:'Blue'},{const:'r',title:'Red'}]},count:{type:'integer',minimum:1,maximum:5},enabled:{type:'boolean'},tags:{type:'array',items:{type:'string',enum:['first','second']}}},required:['color','count','enabled']}}};
const inputRequired=()=>({resultType:'input_required',requestState:'opaque\u0000exact +/% state',inputRequests:{'server-field-request':elicitation}});
async function fixture(){
 let calls=0,replies=0,lose=false,last;const server=createServer(async(req,res)=>{
  if(req.method!=='POST'){res.writeHead(405);res.end();return;}let raw='';for await(const bytes of req)raw+=bytes;const f=JSON.parse(raw);let result;
  if(f.method==='server/discover')result={resultType:'complete',supportedVersions:['2026-07-28'],capabilities:{tools:{},prompts:{},resources:{}}};
  else if(f.method==='tools/list')result={resultType:'complete',tools:[{name:'allowed',inputSchema:{type:'object',properties:{}},outputSchema:{type:'object',properties:{value:{type:'string'}},required:['value'],additionalProperties:false}}]};
  else{
   calls++;if(!f.params.inputResponses)result=inputRequired();else{
    replies++;last=f.params;assert.equal(f.params.requestState,'opaque\u0000exact +/% state');
    if(lose){req.socket.destroy();return;}
    const text='ACTUAL_MCP_INPUT_RESULT';result={resultType:'complete',...(f.method==='tools/call'?{content:[{type:'text',text}],structuredContent:{value:'actual'}}:f.method==='prompts/get'?{messages:[{role:'user',content:{type:'text',text}}]}:{contents:[{uri:f.params.uri,text}]})};
   }
  }
  if(result.resultType==='complete'){result.ttlMs=0;result.cacheScope='private';}
  result._meta={[SERVER_INFO_META_KEY]:{name:'modern-input',version:'1'}};res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,result}));
 });await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
 return {url:'http://127.0.0.1:'+server.address().port+'/mcp',get calls(){return calls;},get replies(){return replies;},get last(){return last;},lose(){lose=true;},close(){server.closeAllConnections();server.close();}};
}
async function connect(upstream,dir){const client=new Client({name:'actor-input-test',version:'1'},{inputRequired:{autoFulfill:false},versionNegotiation:{mode:{pin:'2026-07-28'}},capabilities:{elicitation:{form:{},url:{}}}});await client.connect(new StreamableHTTPClientTransport(new URL(upstream.url)));const input=new MCPInputs(client,{type:'http',url:upstream.url,protocol:'2026-07-28',name:'kagent-0',statePath:join(dir,'state.sqlite'),allowedTools:['allowed']});return {input,async close(){input.close();await client.close();}};}
const answers=[['Blue'],['3'],['false'],['first','second']];
test('real modern SDK resumes form inputs after process-style reopen with exact opaque state and typed values',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'mcp-input-')),upstream=await fixture();let connection;
 try{for(const method of ['tools/call','prompts/get','resources/read']){
  connection=await connect(upstream,dir);const params=method==='tools/call'?{name:'allowed',arguments:{unchanged:'YES'}}:method==='prompts/get'?{name:'review',arguments:{language:'zh'}}:{uri:'test://original'};
  const pending=await connection.input.request(method,params,{timeout:3000});assert.equal(pending.kind,'kagent_mcp_input_required');assert.equal(pending.questions.length,4);assert.deepEqual(pending.questions[0].options,[{label:'Blue'},{label:'Red'}]);assert.equal(Object.hasOwn(pending,'requestState'),false);
  await connection.close();connection=await connect(upstream,dir);const job={id:pending.id,round:pending.round,operation_id:'human-'+method,answers};
  const result=await connection.input.resume(job,{timeout:3000});assert.match(JSON.stringify(result),/ACTUAL_MCP_INPUT_RESULT/);assert.deepEqual(upstream.last.inputResponses,{'server-field-request':{action:'accept',content:{color:'b',count:3,enabled:false,tags:['first','second']}}});
  for(const [key,value] of Object.entries(params))assert.deepEqual(upstream.last[key],value);
  const before=upstream.replies;assert.deepEqual(await connection.input.resume(job,{timeout:3000}),result);assert.equal(upstream.replies,before);await connection.close();connection=null;
 }}finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
test('invalid form answers are rejected before send; declines and cancels are actual MCP responses',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'mcp-input-invalid-')),upstream=await fixture();let connection;
 try{connection=await connect(upstream,dir);let pending=await connection.input.request('tools/call',{name:'allowed',arguments:{}},{timeout:3000});
  const job={id:pending.id,round:pending.round,operation_id:'bad',answers:[['Blue'],['0'],['false'],[]]};await assert.rejects(()=>connection.input.resume(job,{timeout:3000}),/upstream schema/);assert.equal(upstream.replies,0);
  assert.throws(()=>inputResponses(inputRequired(),[['unknown'],['1'],['true'],[]]),/not an offered choice/);
  await connection.input.resume({...job,operation_id:'decline',answers:[[],['3'],['false'],[]]},{timeout:3000});assert.deepEqual(upstream.last.inputResponses,{'server-field-request':{action:'decline'}});
  pending=await connection.input.request('tools/call',{name:'allowed',arguments:{next:true}},{timeout:3000});await connection.input.resume({id:pending.id,round:pending.round,operation_id:'cancel',cancel:true},{timeout:3000});assert.deepEqual(upstream.last.inputResponses,{'server-field-request':{action:'cancel'}});
 }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
test('unknown elicitation resume is never resent with the same or replacement operation ID',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'mcp-input-unknown-')),upstream=await fixture();let connection;
 try{connection=await connect(upstream,dir);const pending=await connection.input.request('tools/call',{name:'allowed',arguments:{}},{timeout:1000}),job={id:pending.id,round:pending.round,operation_id:'uncertain',answers};upstream.lose();await assert.rejects(()=>connection.input.resume(job,{timeout:1000}));assert.equal(upstream.replies,1);await connection.close();connection=await connect(upstream,dir);
  await assert.rejects(()=>connection.input.resume(job,{timeout:1000}),/uncertain/);await assert.rejects(()=>connection.input.resume({...job,operation_id:'replacement'},{timeout:1000}));assert.equal(upstream.replies,1);
 }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
test('URL elicitation preserves the explicit user response without claiming external authentication completed',()=>{
 const pending={resultType:'input_required',requestState:'x',inputRequests:{login:{method:'elicitation/create',params:{mode:'url',message:'Complete login',url:'https://auth.example/verify',elicitationId:'login-id'}}}};
 assert.deepEqual({...inputResponses(pending,[['Continue']])},{login:{action:'accept'}});assert.deepEqual({...inputResponses(pending,[['Decline']])},{login:{action:'decline'}});
});

test('real stdio bridge declares the pending result union and private resume returns the actual schema-conforming result',async()=>{
 const {connect:connectBridge}=await import('./mcp-feature-fixture.mjs');
 const {spawn}=await import('node:child_process');const {resolve}=await import('node:path');
 const dir=mkdtempSync(join(tmpdir(),'mcp-input-bridge-')),upstream=await fixture();let connection;
 try{
  connection=await connectBridge(upstream,dir,{name:'kagent-0',allowedTools:['allowed'],protocol:'2026-07-28',extensions:['elicitation']});
  const listed=await connection.client.listTools();assert.equal(listed.tools[0].outputSchema.anyOf.length,2);
  const pending=JSON.parse((await connection.client.callTool({name:'allowed',arguments:{}})).content[0].text);assert.equal(pending.kind,'kagent_mcp_input_required');
  await connection.close();connection=null;
  const invoke=mode=>new Promise((yes,no)=>{const child=spawn(process.execPath,[resolve('runtime/helpers/mcp-bridge.mjs'),join(dir,'spec.json'),mode],{stdio:['pipe','pipe','pipe']});let out='',err='';child.stdout.on('data',v=>out+=v);child.stderr.on('data',v=>err+=v);child.on('error',no);child.on('close',code=>{if(code!==0)no(new Error(err));else yes(JSON.parse(out));});child.stdin.end(JSON.stringify({id:pending.id,round:pending.round,operation_id:'private-resume',answers}));});
  assert.deepEqual(await invoke('--input-validate'),{valid:true});assert.equal(upstream.replies,0);
  const reply=await invoke('--resume-input');assert.equal(reply.ok,true);assert.deepEqual(reply.result.structuredContent,{value:'actual'});assert.equal(upstream.replies,1);
 }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
