import test from 'node:test';
import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {once} from 'node:events';
import {modelFetch} from '../../runtime/modules/model/policy.mjs';
import {nonstreamEvents,readModelJSON} from '../../runtime/modules/model/nonstream.mjs';
const response={id:'r1',object:'response',status:'completed',model:'fixture',output:[
 {id:'rs1',type:'reasoning',summary:[{type:'summary_text',text:'private'}],encrypted_content:'encrypted-proof'},
 {id:'m1',type:'message',role:'assistant',status:'completed',content:[{type:'output_text',text:'你好\n世界',annotations:[]},{type:'refusal',refusal:'declined'}]},
 {id:'fc1',call_id:'c1',type:'function_call',name:'write',arguments:'{"file_path":"proof","content":"safe"}',status:'completed'}],
 usage:{input_tokens:13,output_tokens:7,input_tokens_details:{cached_tokens:4}}};
const message={id:'m1',type:'message',role:'assistant',model:'fixture',stop_reason:'tool_use',stop_sequence:null,
 content:[{type:'thinking',thinking:'private',signature:'signature-proof'},{type:'redacted_thinking',data:'opaque'},{type:'text',text:'你好\n世界'},{type:'tool_use',id:'c1',name:'write',input:{file_path:'proof',content:'safe'}}],
 usage:{input_tokens:7,output_tokens:7,cache_read_input_tokens:4,cache_creation_input_tokens:2}};
function frames(text){return text.split('\n').filter(line=>line.startsWith('data: ')).map(line=>JSON.parse(line.slice(6)));}
for(const [api,value,endpoint,path] of [['openai-responses',response,'https://model.example/gateway/v1','/gateway/v1/responses'],['anthropic-messages',message,'https://model.example/gateway','/gateway/v1/messages']]) {
 test(api+' sends non-stream upstream and preserves terminal data',async()=>{
  let seen;
  const send=modelFetch(async request=>{seen=await request.json();return Response.json(value,{headers:{'x-test':'preserved','content-encoding':'gzip'}});},{api,endpoint,nonStreaming:true});
  const result=await send('https://model.example'+path,{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({model:'fixture',stream:true,stream_options:{include_usage:true}})});
  assert.equal(seen.stream,false);assert.ok(!seen.stream_options);assert.equal(result.headers.get('x-test'),'preserved');assert.equal(result.headers.get('content-encoding'),null);
  const events=frames(await result.text());
  if(api==='openai-responses') {
   assert.deepEqual(events.at(-1).response,value);
   assert.deepEqual(events.filter(e=>e.type==='response.output_item.done').map(e=>e.item),value.output);
   assert.deepEqual(events.map(e=>e.sequence_number),events.map((_,index)=>index));
  } else {
   assert.equal(events.at(-1).type,'message_stop');assert.deepEqual(events.find(e=>e.type==='message_delta').usage,value.usage);
   assert.equal(events.find(e=>e.delta?.type==='input_json_delta').delta.partial_json,JSON.stringify(value.content.at(-1).input));
   assert.equal(events.find(e=>e.delta?.type==='signature_delta').delta.signature,'signature-proof');
  }
 });
 test(api+' retains HTTP errors and isolates unrelated routes',async()=>{
  const original=new Response('upstream-error',{status:429});let body;
  const send=modelFetch(async request=>{body=await request.json();return original;},{api,endpoint,nonStreaming:true});
  assert.equal(await send('https://model.example'+path,{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"fixture","stream":true}'}),original);
  await send(endpoint+'/mcp',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"fixture","stream":true}'});assert.equal(body.stream,true);
 });
}
test('terminal failures, truncation and unknown blocks are not rewritten as success',()=>{
 for(const status of ['failed','cancelled'])assert.equal(frames(nonstreamEvents({...response,status,error:{code:'controlled',message:'failed'}},'openai-responses')).at(-1).type,'response.failed');
 assert.equal(frames(nonstreamEvents({...response,status:'incomplete',incomplete_details:{reason:'max_output_tokens'}},'openai-responses')).at(-1).type,'response.incomplete');
 assert.equal(frames(nonstreamEvents({...message,stop_reason:'max_tokens'},'anthropic-messages')).find(e=>e.type==='message_delta').delta.stop_reason,'max_tokens');
 for(const [value,api] of [[{...response,status:'in_progress'},'openai-responses'],[{...response,output:[{type:'unadapted',id:'bad'}]},'openai-responses'],[{...message,content:[{type:'unadapted'}]},'anthropic-messages'],[{...message,stop_reason:null},'anthropic-messages']])assert.throws(()=>nonstreamEvents(value,api),/Unsupported or malformed/);
});
test('JSON decoding is bounded and fails without exposing provider text',async()=>{
 await assert.rejects(()=>readModelJSON(new Response('PRIVATE_INVALID_JSON')),/Unsupported or malformed/);
 await assert.rejects(()=>readModelJSON(new Response('x'.repeat(16*1024*1024+1))),/16 MiB/);
});
test('non-streaming body obeys actual network timeout and cancellation',async()=>{
 const server=createServer((_request,res)=>{res.writeHead(200,{'content-type':'application/json'});res.write('{');});server.listen(0,'127.0.0.1');await once(server,'listening');
 try {
  for(const cancel of [false,true]) {
   const endpoint='http://127.0.0.1:'+server.address().port+'/v1';
   const controller=new AbortController();const send=modelFetch(fetch,{api:'openai-responses',endpoint,nonStreaming:true,timeoutMs:cancel?5000:60});
   const timer=cancel?setTimeout(()=>controller.abort(),60):null;
   const started=Date.now();
   try {await assert.rejects(()=>send(endpoint+'/responses',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"fixture"}',signal:controller.signal}));assert.ok(Date.now()-started<2000);}finally{clearTimeout(timer);}
  }
 }finally{server.closeAllConnections();server.close();}
});
