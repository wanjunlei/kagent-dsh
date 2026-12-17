import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync,readFileSync,rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {installModelPolicy} from '../../runtime/modules/model/policy.mjs';

for(const api of ['openai-completions','openai-responses','anthropic-messages'])test(api+' records actual response identity, request header and reasoning usage',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-metering-')),path=join(dir,'usage.jsonl');
  const original=globalThis.fetch,previous=process.env.DSH_KAGENT_USAGE_FILE;const events=new Map();
  process.env.DSH_KAGENT_USAGE_FILE=path;
  const usage={input_tokens:10,output_tokens:5,output_tokens_details:{reasoning_tokens:3}};
  const value=api==='openai-completions'?{id:'chat-actual',model:'returned-model',usage:{prompt_tokens:10,completion_tokens:5,completion_tokens_details:{reasoning_tokens:3}}}:
    api==='openai-responses'?{type:'response.completed',response:{id:'response-actual',model:'returned-model',usage}}:
      {type:'message_start',message:{id:'message-actual',model:'returned-model',usage}};
  globalThis.fetch=async()=>new Response('data: '+JSON.stringify(value)+'\n\ndata: [DONE]\n\n',{headers:{'content-type':'text/event-stream','x-request-id':'request-actual'}});
  try{
    installModelPolicy({on(name,fn){events.set(name,fn);}},{endpoint:'https://model.example/v1',api});
    const suffix=api==='openai-completions'?'/chat/completions':api==='openai-responses'?'/responses':'/v1/messages';
    const iterator=events.get('llm/stream')({model:'requested-model'},()=> (async function*(){
      const response=await globalThis.fetch('https://model.example/v1'+suffix,{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"requested-model"}'});await response.text();
      yield {type:'usage',usage:{inputTokens:10,outputTokens:5,cacheReadTokens:0,cacheWriteTokens:0}};
      yield {type:'finish',reason:{kind:'stop'}};
    })());
    for await(const _ of iterator){}
    const row=JSON.parse(readFileSync(path,'utf8'));assert.equal(row.requestID,'request-actual');assert.equal(row.responseModel,'returned-model');
    assert.equal(row.responseID,api==='openai-completions'?'chat-actual':api==='openai-responses'?'response-actual':'message-actual');
    assert.equal(row.reasoningOutputTokens,3);assert.equal(row.partial,false);assert.equal(row.model,'requested-model');
  }finally{events.get('dispose')?.();globalThis.fetch=original;if(previous===undefined)delete process.env.DSH_KAGENT_USAGE_FILE;else process.env.DSH_KAGENT_USAGE_FILE=previous;rmSync(dir,{recursive:true,force:true});}
});
