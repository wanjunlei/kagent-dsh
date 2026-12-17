import { appendFileSync } from 'node:fs';
import { AsyncLocalStorage } from 'node:async_hooks';
import { nonstreamEvents,readModelJSON } from './nonstream.mjs';
import {callerHeaders,tlsDispatcher} from '../transport/policy.mjs';
import {selectChoiceJSON,selectChoiceStream} from './choices.mjs';
import {estimateCost,recordCost} from './costs.mjs';
import {dirname,join} from 'node:path';
import {providerToken} from './credentials.mjs';
const calls = new AsyncLocalStorage();

function observeUsage(value, call) {
  if(call){
    const envelope=value?.response??value?.message??value;
    for(const [field,key] of [['responseID','id'],['responseModel','model']])
      if(typeof envelope?.[key]==='string')call[field]=envelope[key].slice(0,1024);
  }
  const usage=value?.usage ?? value?.response?.usage ?? value?.message?.usage;
  if(call && usage && typeof usage==='object') {
    const input=usage.input_tokens??usage.prompt_tokens,output=usage.output_tokens??usage.completion_tokens;
    call.wireInput ||= Number.isSafeInteger(input) && input>=0;
    call.wireOutput ||= Number.isSafeInteger(output) && output>=0;
    call.wireUsage=!!(call.wireInput && call.wireOutput);
    const reasoning=usage.output_tokens_details?.reasoning_tokens??usage.completion_tokens_details?.reasoning_tokens??usage.reasoning_tokens;
    if(Number.isSafeInteger(reasoning)&&reasoning>=0)call.reasoningOutputTokens=reasoning;
  }
}

function observeStream(response, call) {
  if(!call || !response.body || !response.headers.get('content-type')?.includes('text/event-stream')) return response;
  let buffer=''; const decoder=new TextDecoder();
  const body=response.body.pipeThrough(new TransformStream({transform(bytes,controller){
    buffer+=decoder.decode(bytes,{stream:true});
    let end;
    while((end=buffer.indexOf('\n'))>=0) {
      const line=buffer.slice(0,end).trim();buffer=buffer.slice(end+1);
      if(line.startsWith('data:')) { try{observeUsage(JSON.parse(line.slice(5)),call);}catch{} }
    }
    // Usage observation must not accumulate unbounded provider output.
    if(buffer.length>1024*1024) buffer='';
    controller.enqueue(bytes);
  }}));
  return new Response(body,{status:response.status,statusText:response.statusText,headers:response.headers});
}

// Match only the configured model route. MCP and unrelated HTTP calls retain
// their original request and TLS/egress handling.
export function modelFetch(original, policy) {
  const dispatchers=new Map();
  const send=async function(input, init) {
    const active=calls.getStore()?.policy ?? policy;
    const endpoint = active.endpoint ? new URL(active.endpoint) : null;
    const request = new Request(input, init);
    const url = new URL(request.url);
    const api=active.api ?? (url.pathname.endsWith('/responses')?'openai-responses':url.pathname.endsWith('/messages')?'anthropic-messages':'openai-completions');
    const suffix={'openai-completions':'/chat/completions','openai-responses':'/responses','anthropic-messages':'/v1/messages'}[api];
    if (!endpoint || !suffix || request.method !== 'POST' || url.origin !== endpoint.origin ||
        url.pathname !== endpoint.pathname.replace(/\/$/, '')+suffix ||
        !request.headers.get('content-type')?.includes('application/json')) return original(request);
    let body;
    try { body = await request.clone().json(); } catch { return original(request); }
    if (!body.model) return original(request);
    Object.assign(body, active.request ?? {});
    if (Object.hasOwn(active.request ?? {}, 'max_completion_tokens')) delete body.max_tokens;
    if (Object.hasOwn(active.request ?? {}, 'max_tokens')) delete body.max_completion_tokens;
    if (active.nonStreaming) { body.stream = false; delete body.stream_options; }
    const signal = active.timeoutMs > 0 ? AbortSignal.any([request.signal, AbortSignal.timeout(active.timeoutMs)]) : request.signal;
    const headers = callerHeaders(active,Object.fromEntries(request.headers));
    if(active.authHeader==='api-key')headers.delete('authorization');
    if(active.credential){headers.delete('api-key');headers.set('authorization','Bearer '+await providerToken(active.credential,signal));}
    headers.delete('content-length');
    if(active.nonStreaming)headers.set('accept','application/json');
    if(!dispatchers.has(active))dispatchers.set(active,tlsDispatcher(active.tls));
    const dispatcher=dispatchers.get(active);
    for(const [key,value] of Object.entries(active.query??{}))url.searchParams.set(key,value);
    const routed=new Request(url,request);
    const response = await original(new Request(routed, {body: JSON.stringify(body), headers, signal,...(active.apiKeyPassthrough||active.credential?{redirect:'error'}:{})}),dispatcher?{dispatcher}:undefined);
    const call=calls.getStore();
    if(call)call.requestID=(response.headers.get('x-request-id')??response.headers.get('request-id')??'').slice(0,1024);
    if (!active.nonStreaming || !response.ok) return observeStream(response.ok&&active.choices>1?selectChoiceStream(response):response,call);
    // Upstream really receives stream:false; only the private SDK-facing
    // transport is adapted. Provider states, tools, signatures and usage stay intact.
    const rawValue = await readModelJSON(response,signal);
    const value = active.choices>1?selectChoiceJSON(rawValue):rawValue;
    const events=nonstreamEvents(value,api);
    observeUsage(value,call);
    const outHeaders = new Headers(response.headers);
    for (const name of ['content-length','content-encoding']) outHeaders.delete(name);
    outHeaders.set('content-type','text/event-stream');
    return new Response(events, {status:response.status, headers:outHeaders});
  };
  send.close=()=>Promise.all([...dispatchers.values()].filter(Boolean).map(d=>d.close()));
  return send;
}

export function installModelPolicy(ctx, policy) {
  const original = globalThis.fetch;
  const wrapped = modelFetch(original, policy);
  globalThis.fetch = wrapped;
  ctx.on('dispose', () => { if (globalThis.fetch === wrapped) globalThis.fetch = original; return wrapped.close(); });
  ctx.on('agent/request', async (_payload, next) => {
    const options=await next();
    return {...options,...(policy.routes?.[options.provider] ?? policy).controls};
  });
  ctx.on('llm/stream', (options, next) => (async function* () {
    const active=policy.routes?.[options.provider] ?? policy;
    const start = new Date().toISOString();
    let usage, finish; const call={wireUsage:false,policy:active};
    try {
      const iterator=next()[Symbol.asyncIterator]();
      try { while(true) {
        const result=await calls.run(call,()=>iterator.next());
        if(result.done) break;
        const chunk=result.value;
        if (chunk.type === 'usage') usage = chunk.usage;
        if (chunk.type === 'finish') finish = chunk.reason;
        yield chunk;
      }} finally {await calls.run(call,()=>iterator.return?.());}
    } finally {
      if (process.env.DSH_KAGENT_USAGE_FILE) {
        const partial=!usage || !call.wireUsage || !finish || (finish.kind === 'aborted' || finish.kind === 'error');
        const row={provider:active.provider || 'OpenAI',model:options.model,start,end:new Date().toISOString(),
          responseID:call.responseID,responseModel:call.responseModel,requestID:call.requestID,reasoningOutputTokens:call.reasoningOutputTokens,
          usage,stopReason:finish?.kind ?? 'unknown',errorType:finish?.failure?.code,
          partial,canceled:finish?.kind === 'aborted',cost:estimateCost(active.pricing,usage,call.wireUsage,partial)};
        appendFileSync(process.env.DSH_KAGENT_USAGE_FILE,JSON.stringify(row)+'\n', {mode:0o600});
        recordCost(join(dirname(process.env.DSH_KAGENT_USAGE_FILE),'model-costs.sqlite'),row);
      }
    }
  })());
}
