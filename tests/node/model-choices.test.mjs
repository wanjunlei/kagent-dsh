import test from 'node:test';
import assert from 'node:assert/strict';
import {selectChoiceJSON,selectChoiceStream} from '../../runtime/modules/model/choices.mjs';
import {modelFetch} from '../../runtime/modules/model/policy.mjs';
test('interleaved SSE choices cannot mix text or tool calls into the chosen branch',async()=>{
 const rows=[{choices:[{index:1,delta:{content:'OTHER',tool_calls:[{index:0,id:'other-call'}]}}]},
  {choices:[{index:0,delta:{content:'FIRST'}}]}, {choices:[{index:1,delta:{content:'OTHER TAIL'},finish_reason:'stop'},{index:0,delta:{},finish_reason:'stop'}]},
  {choices:[],usage:{prompt_tokens:10,completion_tokens:12}}];
 const body=rows.map(row=>'data: '+JSON.stringify(row)+'\r\n\r\n').join('')+'data: [DONE]\r\n\r\n';
 const stream=new ReadableStream({start(c){const bytes=new TextEncoder().encode(body);for(let i=0;i<bytes.length;i+=7)c.enqueue(bytes.slice(i,i+7));c.close();}});
 const out=await selectChoiceStream(new Response(stream,{headers:{'content-type':'text/event-stream'}})).text();
 assert.match(out,/FIRST/);assert.doesNotMatch(out,/OTHER|other-call/);assert.match(out,/"completion_tokens":12/);
});
test('missing, duplicate and malformed selected candidates fail without fallback to another choice',async()=>{
 assert.throws(()=>selectChoiceJSON({choices:[{index:1,message:{content:'WRONG'}}]}));
 assert.throws(()=>selectChoiceJSON({choices:[{index:0},{index:0}]}));
 const response=new Response('data: {"choices":[{"index":1}]}\n\ndata: [DONE]\n\n',{headers:{'content-type':'text/event-stream'}});
 await assert.rejects(()=>selectChoiceStream(response).text(),/index 0/);
});
test('multi-choice JSON sends n and exposes only index 0 while preserving actual total usage',async()=>{
 const send=modelFetch(async(request)=>{const body=await request.json();assert.equal(body.n,2);return Response.json({id:'n2',model:'m',choices:[{index:1,message:{role:'assistant',content:'SECOND'},finish_reason:'stop'},{index:0,message:{role:'assistant',content:'FIRST'},finish_reason:'stop'}],usage:{prompt_tokens:10,completion_tokens:20}});},{endpoint:'https://model.example/v1',choices:2,request:{n:2},nonStreaming:true});
 try{const response=await send('https://model.example/v1/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"m"}'});const out=await response.text();assert.match(out,/FIRST/);assert.doesNotMatch(out,/SECOND/);assert.match(out,/"completion_tokens":20/);}finally{await send.close();}
});
