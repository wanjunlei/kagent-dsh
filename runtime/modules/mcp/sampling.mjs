// MCP sampling uses the same configured model route, never a server-selected
// endpoint or credential. Generation and human release are separate phases.
import {callerHeaders,tlsDispatcher} from '../transport/policy.mjs';
import {providerToken} from '../model/credentials.mjs';
import {readModelJSON} from '../model/nonstream.mjs';
import {estimateCost,recordCost} from '../model/costs.mjs';
import {dirname,join} from 'node:path';

export function samplingMessages(params,settings){
 if(!settings?.model||!settings.policy?.endpoint||settings.policy.api!=='openai-completions')throw new Error('Sampling requires the configured OpenAI-compatible model route');
 if(!Number.isSafeInteger(params.maxTokens)||params.maxTokens<1||params.maxTokens>Math.min(settings.maxTokens??8192,8192))throw new Error('Sampling output bound is invalid');
 if(params.includeContext&&params.includeContext!=='none')throw new Error('Sampling never includes Actor history or other MCP context');
 if(params.tools?.length||params.toolChoice&&params.toolChoice.mode!=='none')throw new Error('Sampling tool execution is not advertised');
 if(!Array.isArray(params.messages)||!params.messages.length||params.messages.length>32)throw new Error('Sampling messages exceed bounds');
 const messages=[];
 if(params.systemPrompt!==undefined){if(typeof params.systemPrompt!=='string')throw new Error('Invalid sampling system prompt');messages.push({role:'system',content:params.systemPrompt});}
 for(const message of params.messages){
  if(!['user','assistant'].includes(message.role))throw new Error('Invalid sampling role');
  const blocks=Array.isArray(message.content)?message.content:[message.content];
  if(blocks.length>24||blocks.some(b=>b?.type!=='text'||typeof b.text!=='string'))throw new Error('This sampling capability accepts text content only');
  messages.push({role:message.role,content:blocks.map(b=>b.text).join('\n')});
 }
 if(Buffer.byteLength(JSON.stringify(messages))>32768)throw new Error('Sampling prompt exceeds 32 KiB');
 if(params.temperature!==undefined&&(!Number.isFinite(params.temperature)||params.temperature<0||params.temperature>2))throw new Error('Invalid sampling temperature');
 if(params.stopSequences!==undefined&&(!Array.isArray(params.stopSequences)||params.stopSequences.length>8||params.stopSequences.some(v=>typeof v!=='string'||v.length>256)))throw new Error('Invalid sampling stop sequences');
 return messages;
}

export async function sampleConfigured(params,settings,options={}){
 const messages=samplingMessages(params,settings),policy=settings.policy;
 const signal=AbortSignal.any([...(options.signal?[options.signal]:[]),AbortSignal.timeout(Math.min(policy.timeoutMs||60000,60000))]);
 const url=new URL(policy.endpoint.replace(/\/$/,'')+'/chat/completions');
 for(const [k,v] of Object.entries(policy.query??{}))url.searchParams.set(k,v);
 const headers=callerHeaders(policy,{authorization:'Bearer '+(process.env.DSH_KAGENT_GATEWAY_TOKEN??'kagent-egress-placeholder'),...settings.headers,'content-type':'application/json',accept:'application/json'});
 if(policy.credential){headers.delete('api-key');headers.set('authorization','Bearer '+await providerToken(policy.credential,signal));}
 if(policy.authHeader==='api-key')headers.delete('authorization');
 const dispatcher=tlsDispatcher(policy.tls),start=new Date().toISOString();
 let usage,value,response;
 try{
  // Credentials stay on the configured route. No redirects or automatic retry.
  const body={...policy.request,model:settings.model,messages,stream:false,n:1,max_tokens:params.maxTokens,...(params.temperature!==undefined?{temperature:params.temperature}:{}),...(params.stopSequences?.length?{stop:params.stopSequences}:{})};
  if(Object.hasOwn(policy.request??{},'max_completion_tokens')){delete body.max_tokens;body.max_completion_tokens=params.maxTokens;}
  response=await fetch(url,{method:'POST',headers,body:JSON.stringify(body),redirect:'error',signal,...(dispatcher?{dispatcher}:{})});
  if(!response.ok)throw new Error('Configured sampling model rejected the request');
  value=await readModelJSON(response,signal);
  const choice=value.choices?.find(c=>c.index===0)??value.choices?.[0],text=choice?.message?.content;
  if(typeof text!=='string'||!text.trim()||Buffer.byteLength(text)>6000||choice.message.tool_calls?.length)throw new Error('Sampling response is not bounded text');
  const u=value.usage;
  if(Number.isSafeInteger(u?.prompt_tokens)&&u.prompt_tokens>=0&&Number.isSafeInteger(u.completion_tokens)&&u.completion_tokens>=0){
   const cached=u.prompt_tokens_details?.cached_tokens??u.prompt_cache_hit_tokens??0;
   if(!Number.isSafeInteger(cached)||cached<0||cached>u.prompt_tokens)throw new Error('Invalid sampling usage');
   usage={inputTokens:u.prompt_tokens-cached,outputTokens:u.completion_tokens,cacheReadTokens:cached,cacheWriteTokens:0};
  }
  const call={provider:policy.provider??'OpenAI',model:settings.model,responseModel:value.model,responseID:value.id,requestID:response.headers.get('x-request-id')??'',start,end:new Date().toISOString(),usage,partial:!usage,canceled:false,stopReason:choice.finish_reason==='length'?'max-tokens':'stop',reasoningOutputTokens:value.usage?.completion_tokens_details?.reasoning_tokens??0};
  if(settings.statePath){call.cost=estimateCost(policy.pricing,usage,!!usage,!usage);recordCost(join(dirname(settings.statePath),'sampling-costs.sqlite'),call);}
  return {result:{role:'assistant',model:value.model??settings.model,content:{type:'text',text},stopReason:choice.finish_reason==='length'?'maxTokens':choice.finish_reason==='stop'?'endTurn':'stopSequence'},call};
 }finally{await dispatcher?.close();}
}
