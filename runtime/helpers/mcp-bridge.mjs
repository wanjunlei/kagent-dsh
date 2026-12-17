// Standard MCP over stdio on the DSH side; policy-enforced upstream transport.
import { readFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
import { Client, StreamableHTTPClientTransport, SUPPORTED_PROTOCOL_VERSIONS,PROTOCOL_VERSION_META_KEY,SERVER_INFO_META_KEY,CLIENT_INFO_META_KEY,CLIENT_CAPABILITIES_META_KEY,LOG_LEVEL_META_KEY,SUBSCRIPTION_ID_META_KEY } from '@modelcontextprotocol/client';
import { StdioClientTransport } from '@modelcontextprotocol/client/stdio';
import {writeJSON,waitForApproval} from '../modules/approvals/gate.mjs';
import {MCPFeatures} from '../modules/mcp/features.mjs';
import {callerHeaders,tlsDispatcher} from '../modules/transport/policy.mjs';
import {ModernSubscriptions} from '../modules/mcp/modern.mjs';
import {MCPInputs} from '../modules/mcp/input.mjs';

// Legacy SSE is absent from ACP and from SDK v2. Keep its message endpoint
// same-origin so a server cannot redirect configured credentials elsewhere.
class LegacySSETransport {
  constructor(url, headers) { this.url = new URL(url); this.headers=headers; this.abort=new AbortController(); }
  async start() {
    const response=await mcpFetch(this.url,{headers:{...this.headers,accept:'text/event-stream'},signal:this.abort.signal});
    if(!response.ok || !response.body) throw new Error('SSE connection failed');
    let resolve,reject;
    const ready=new Promise((yes,no)=>{resolve=yes;reject=no;});
    this.pump=(async()=>{
      let buffer=''; const decoder=new TextDecoder();
      try {
        for await(const bytes of response.body) {
          buffer+=decoder.decode(bytes,{stream:true});buffer=buffer.replace(/\r\n/g,'\n');
          if(buffer.length>16*1024*1024) throw new Error('SSE frame too large');
          let end;
          while((end=buffer.indexOf('\n\n'))>=0) {
            const frame=buffer.slice(0,end);buffer=buffer.slice(end+2);
            const event=frame.split('\n').find(l=>l.startsWith('event:'))?.slice(6).trim();
            const data=frame.split('\n').filter(l=>l.startsWith('data:')).map(l=>l.slice(5).trimStart()).join('\n');
            if(event==='endpoint') {
              const endpoint=new URL(data,this.url);
              if(endpoint.origin!==this.url.origin || endpoint.username || endpoint.password) throw new Error('Cross-origin SSE endpoint refused');
              this.endpoint=endpoint;resolve();
            } else if(data && (!event || event==='message')) this.onmessage?.(JSON.parse(data));
          }
        }
        throw new Error('SSE connection closed');
      } catch(error) { reject(error); if(!this.abort.signal.aborted) this.onerror?.(error); this.onclose?.(); }
    })();
    const timer=setTimeout(()=>reject(new Error('SSE endpoint timeout')),10000);
    try { await ready; } finally {clearTimeout(timer);}
  }
  async send(message) {
    const r=await mcpFetch(this.endpoint,{method:'POST',headers:{...this.headers,'content-type':'application/json'},body:JSON.stringify(message),signal:this.abort.signal});
    await r.body?.cancel(); if(!r.ok) throw new Error('SSE message failed');
  }
  async close() {this.abort.abort();await this.pump;}
}

const spec=JSON.parse(readFileSync(process.argv[2],'utf8'));
const dispatcher=tlsDispatcher(spec.tls);
// A read timeout measures an outstanding read, not the total SSE session age.
// Keep the transport's own abort signal so cancellation still closes sockets.
async function mcpFetch(input,init) {
  const request=new Request(input,init);const idle=new AbortController();
  const response=await fetch(new Request(request,{signal:AbortSignal.any([request.signal,idle.signal]),redirect:'error'}),dispatcher?{dispatcher}:undefined);
  if(!response.body || !response.headers.get('content-type')?.includes('text/event-stream')) return response;
  const reader=response.body.getReader();
  return new Response(new ReadableStream({
    async pull(controller){
      const timer=setTimeout(()=>idle.abort(new Error('MCP SSE read timeout')),spec.readTimeoutMs??300000);
      try{const r=await reader.read();if(r.done)controller.close();else controller.enqueue(r.value);}
      catch(error){controller.error(error);}finally{clearTimeout(timer);}
    },
    async cancel(reason){idle.abort(reason);await reader.cancel(reason);}
  }),{status:response.status,statusText:response.statusText,headers:response.headers});
}
const entries=value=>Object.fromEntries((value??[]).map(e=>[e.name,e.value]));
const headers=Object.fromEntries(callerHeaders(spec,entries(spec.headers)));
const allowed=spec.allowedTools;
const mayCall=name=>!allowed?.length || allowed.includes('*') || allowed.includes(name);
let transport;
if(spec.type==='http') transport=new StreamableHTTPClientTransport(new URL(spec.url),{requestInit:{headers},fetch:mcpFetch});
else if(spec.type==='sse') transport=new LegacySSETransport(spec.url,headers);
else {
  const env={};
  for(const name of ['PATH','HOME','LANG','LC_ALL','TMPDIR','NODE_EXTRA_CA_CERTS','SSL_CERT_FILE','SSL_CERT_DIR','CURL_CA_BUNDLE']) if(process.env[name]) env[name]=process.env[name];
  Object.assign(env,entries(spec.env));
  transport=new StdioClientTransport({command:spec.command,args:spec.args??[],env,cwd:spec.cwd||process.cwd(),stderr:'inherit'});
}
const pending=new Map();
const protocol={modern:false,version:''};
const info={name:'dsh-kagent-mcp-bridge',version:'0.3.0'};
const send=value=>{
  if(protocol.modern&&value.result){
    const result={...value.result,resultType:'complete',_meta:{...value.result._meta,[SERVER_INFO_META_KEY]:info}};
    if(value.result.tools||value.result.resources||value.result.resourceTemplates||value.result.prompts||value.result.contents){result.ttlMs=0;result.cacheScope='private';}
    if(result.tools)result.tools=result.tools.map(({execution,...tool})=>tool);
    value={...value,result};
  }
  process.stdout.write(JSON.stringify({jsonrpc:'2.0',...value})+'\n');
};
const emitNotice=frame=>protocol.modern?subscriptions.publish(frame):send(frame);
let closed=false,initialized=false,noticeScheduled=false,toolsEpoch=0;
const dirtyLists=new Set();
const resourceUpdates=new Set();
const listEpochs={resources:0,prompts:0};
let discoveries=Promise.resolve();
function publishListChanges(){
  if(closed||!initialized||(!dirtyLists.size&&!resourceUpdates.size)||noticeScheduled)return;
  noticeScheduled=true;
  setImmediate(()=>{
    noticeScheduled=false;
    if(closed||!initialized)return;
    for(const kind of dirtyLists)emitNotice({method:`notifications/${kind}/list_changed`});
    dirtyLists.clear();
    for(const uri of resourceUpdates)emitNotice({method:'notifications/resources/updated',params:{uri}});
    resourceUpdates.clear();
  });
}
const listChanged=Object.fromEntries(['tools','resources','prompts'].map(kind=>[kind,{
  autoRefresh:false,debounceMs:0,onChanged:()=>{
    // SDK invalidates its cache before dispatch. DSH's SDK also invalidates
    // resource lists/templates even though it has no resource-change UI.
    if(kind==='tools')toolsEpoch++;else listEpochs[kind]++;
    dirtyLists.add(kind);publishListChanges();
  }
}]));
const client=new Client({name:'dsh-kagent-mcp-bridge',version:'0.2.0'},{
  inputRequired:{autoFulfill:false},
  capabilities:{...(spec.extensions?.includes('elicitation')?{elicitation:{form:{},url:{}}}:{}),...(spec.extensions?.includes('sampling')?{sampling:{}}:{}),...(spec.extensions?.includes('roots')?{roots:{}}:{})},
  listChanged,versionNegotiation:{mode:spec.protocol==='auto'?'auto':!spec.protocol||spec.protocol==='legacy'?'legacy':{pin:spec.protocol}}
});
const features=new MCPFeatures(client,spec,frame=>{
  if(resourceUpdates.size>=1024&&!resourceUpdates.has(frame.params.uri))return;
  resourceUpdates.add(frame.params.uri);publishListChanges();
});
const subscriptions=new ModernSubscriptions(features,send);
const mayInvoke=name=>features.isTool(name)||mayCall(name);
function capabilities(modern=false){
 const upstream=client.getServerCapabilities()??{};
 return {tools:{...(upstream.tools?.listChanged?{listChanged:true}:{})},
  ...Object.fromEntries(['resources','prompts'].filter(kind=>upstream[kind]).map(kind=>[kind,{...(upstream[kind].listChanged?{listChanged:true}:{}),...(kind==='resources'&&features.enabled.has('resources')&&upstream.resources.subscribe?{subscribe:true}:{})}])),
  ...(!modern&&features.taskSupport?{tasks:{requests:{tools:{call:{}}},list:{},...(features.caps.tasks.cancel?{cancel:{}}:{})}}:{})};
}
async function discoverList(kind,method,params,options){
  const epoch=listEpochs[kind];
  const result=await client[method](params??{},{...options,cacheMode:'refresh'});
  if(epoch!==listEpochs[kind])throw new Error('MCP list changed during discovery');
  return result;
}
async function close(){
  if(closed)return;closed=true;for(const c of pending.values())c.abort();
  if(spec.type==='http'&&spec.terminateOnClose!==false&&transport.sessionId){
    let timer;
    try{await Promise.race([transport.terminateSession().catch(()=>{}),new Promise(resolve=>{timer=setTimeout(resolve,2000);})]);}finally{clearTimeout(timer);}
  }
  await client.close().catch(()=>{});
}
process.on('SIGTERM',()=>{void close().finally(()=>process.exit(0));});
process.on('SIGINT',()=>{void close().finally(()=>process.exit(0));});
try {
  if(process.argv[3]==='--input-validate'){
    let raw='';for await(const chunk of process.stdin){raw+=chunk;if(raw.length>1048576)throw new Error('Input validation request exceeds 1 MiB');}
    const input=new MCPInputs(client,spec);try{input.validate(JSON.parse(raw));process.stdout.write('{"valid":true}\n');}catch{process.stdout.write('{"valid":false}\n');}finally{input.close();}
    await close();await features.close();await dispatcher?.close();process.exit(0);
  }
  await client.connect(transport,{timeout:spec.timeoutMs??30000});
  features.attachTransport(transport);
  if(process.argv[3]==='--resume-input'){
    let raw='';for await(const chunk of process.stdin){raw+=chunk;if(raw.length>1048576)throw new Error('Input resume request exceeds 1 MiB');}
    if(!features.inputs)throw new Error('MCP input continuation is disabled');
    try{const result=await features.inputs.resume(JSON.parse(raw),{timeout:spec.timeoutMs??30000});process.stdout.write(JSON.stringify({ok:true,result,modelCalls:features.inputs.samplingCalls??[]})+'\n');}catch{process.stdout.write('{"ok":false,"sent":true}\n');}
    await close();
  }else if(process.argv[3]==='--approved-call'){
    let raw='';for await(const chunk of process.stdin){raw+=chunk;if(Buffer.byteLength(raw)>16*1024*1024)throw new Error('Approved request too large');}
    const job=JSON.parse(raw);
    if(!spec.requireApproval || !mayInvoke(job.name))throw new Error('Not an approved server/tool');
    // Announce the attempt before sending tools/call. The owner treats a
    // transport failure after this point as uncertain and never retries it.
    try{
      const options={timeout:spec.timeoutMs??30000};
      const result=features.isTool(job.name)?await features.call(job.name,job.arguments??{},options):await features.callUpstream({name:job.name,arguments:job.arguments??{}},options);
      process.stdout.write(JSON.stringify({ok:true,result})+'\n');
    }catch{process.stdout.write(JSON.stringify({ok:false,sent:true})+'\n');}
    await close();
  } else {
  const lines=createInterface({input:process.stdin,crlfDelay:Infinity});
  const tasks=new Set();
  async function handle(f) {
    const offered=f.params?._meta?.[PROTOCOL_VERSION_META_KEY];
    if(!protocol.modern&&features.enabled.has('modern')&&offered==='2026-07-28'){
      protocol.modern=true;protocol.version=offered;initialized=true;
    }
    if(f.method==='notifications/initialized'){initialized=true;publishListChanges();return;}
    if(f.method==='notifications/cancelled'){pending.get(f.params?.requestId)?.abort();return;}
    if(f.id===undefined)return;
    if(pending.has(f.id)){send({id:f.id,error:{code:-32602,message:'Duplicate MCP request ID'}});return;}
    if(protocol.modern&&f.method!=='server/discover'&&f.params?._meta?.[PROTOCOL_VERSION_META_KEY]!==protocol.version){send({id:f.id,error:{code:-32602,message:'Missing or changed MCP protocol envelope'}});return;}
    if(protocol.modern&&['initialize','ping','resources/subscribe','resources/unsubscribe','tasks/get','tasks/result','tasks/list','tasks/cancel'].includes(f.method)){send({id:f.id,error:{code:-32601,message:'Method is absent from the negotiated MCP revision'}});return;}
    if(protocol.modern&&f.method!=='server/discover'&&f.params?._meta){
      const meta={...f.params._meta};
      for(const key of [PROTOCOL_VERSION_META_KEY,CLIENT_INFO_META_KEY,CLIENT_CAPABILITIES_META_KEY,LOG_LEVEL_META_KEY,SUBSCRIPTION_ID_META_KEY])delete meta[key];
      f={...f,params:{...f.params,_meta:Object.keys(meta).length?meta:undefined}};
    }
    if(pending.size>=32){send({id:f.id,error:{code:-32000,message:'Too many concurrent MCP requests'}});return;}
    const abort=new AbortController();pending.set(f.id,abort);
    const options={signal:abort.signal,timeout:spec.timeoutMs??30000};
    try {
      let result;
      switch(f.method) {
        case 'server/discover': {
          if(!features.enabled.has('modern')){send({id:f.id,error:{code:-32601,message:'Modern MCP is disabled'}});return;}
          // The pinned SDK exports legacy defaults separately from its opt-in wire revision.
          const versions=['2026-07-28'];
          const offered=f.params?._meta?.[PROTOCOL_VERSION_META_KEY]??versions[0];
          if(!versions.includes(offered))throw Object.assign(new Error('Unsupported MCP revision'),{code:-32602});
          protocol.modern=true;protocol.version=offered;initialized=true;
          result={supportedVersions:versions,capabilities:capabilities(true),...(client.getInstructions()?{instructions:client.getInstructions()}:{}),ttlMs:0,cacheScope:'private'};
          publishListChanges();break;
        }
        case 'initialize':
          if(!SUPPORTED_PROTOCOL_VERSIONS.includes(f.params?.protocolVersion)||f.params.protocolVersion>='2026-07-28')throw Object.assign(new Error(),{code:-32602});
          result={protocolVersion:f.params.protocolVersion,capabilities:capabilities(),serverInfo:info,...(client.getInstructions()?{instructions:client.getInstructions()}: {})};break;
        case 'subscriptions/listen':
          if(!protocol.modern){send({id:f.id,error:{code:-32601,message:'Subscriptions require modern MCP'}});return;}
          await subscriptions.listen(f.id,f.params?.notifications,options);return;
        case 'ping':result={};break;
        case 'tools/list':
          discoveries=discoveries.catch(()=>{}).then(async()=>{
            const epoch=toolsEpoch;
            // SDK v2 walks the complete paginated list. A failed/overlapped
            // generation must not replace the last valid approval identities.
            const listed=client.getServerCapabilities()?.tools?await client.listTools(f.params??{},{...options,cacheMode:'refresh'}):{tools:[]};
            if(epoch!==toolsEpoch)throw new Error('Tool list changed during discovery');
            const names=listed.tools.map(t=>t.name);
            if(new Set(names).size!==names.length)throw new Error('Duplicate MCP discovery identity');
            if(listed.tools.some(t=>features.isTool(t.name)))throw new Error('Upstream tool conflicts with an adapter tool');
            const filtered={...listed,tools:[...listed.tools.filter(t=>mayCall(t.name)).map(t=>features.inputs&&t.outputSchema?{...t,outputSchema:{type:'object',anyOf:[t.outputSchema,{type:'object',properties:{kind:{const:'kagent_mcp_input_required'},id:{type:'string'},round:{type:'integer'},server:{type:'string'},questions:{type:'array'}},required:['kind','id','round','server','questions']} ]}}:t),...features.tools()]};
            if(spec.approvalToolsPath)writeJSON(spec.approvalToolsPath,filtered.tools.map(t=>t.name));
            return filtered;
          });
          result=await discoveries;
          break;
        case 'tools/call':
          if(!mayInvoke(f.params?.name)){send({id:f.id,error:{code:-32602,message:'Tool is not allowed by the AgentTemplate'}});return;}
          if(spec.requireApproval&&f.params.task)throw Object.assign(new Error('Use the task adapter tool for protected task creation'),{code:-32602});
          if(features.isTool(f.params.name))await features.validateCall(f.params.name,f.params.arguments??{},options);
          if(spec.requireApproval)await waitForApproval(spec,f.params,abort.signal);
          result=features.isTool(f.params.name)?await features.call(f.params.name,f.params.arguments??{},options):await features.callUpstream(f.params,options);break;
        case 'resources/list':result=await discoverList('resources','listResources',f.params,options);break;
        case 'resources/templates/list':result=await discoverList('resources','listResourceTemplates',f.params,options);break;
        case 'resources/read':
          result=features.inputs?await features.inputs.request('resources/read',f.params,options):await client.readResource(f.params,{...options,cacheMode:'refresh'});
          if(result.kind==='kagent_mcp_input_required')result={contents:[{uri:f.params.uri,text:JSON.stringify(result)}]};break;
        case 'resources/subscribe':
          if(!features.enabled.has('resources')){send({id:f.id,error:{code:-32601,message:'Resource subscriptions are disabled'}});return;}
          result=await features.subscribe(f.params?.uri,options);break;
        case 'resources/unsubscribe':
          if(!features.enabled.has('resources')){send({id:f.id,error:{code:-32601,message:'Resource subscriptions are disabled'}});return;}
          result=await features.unsubscribe(f.params?.uri,options);break;
        case 'prompts/list':result=await discoverList('prompts','listPrompts',f.params,options);break;
        case 'prompts/get':result=await client.getPrompt(f.params,options);break;
        case 'tasks/get':case 'tasks/result':case 'tasks/list':case 'tasks/cancel':
          if(!features.taskSupport){send({id:f.id,error:{code:-32601,message:'MCP tasks are disabled'}});return;}
          result=await features.task(f.method,f.params??{},options);break;
        default:send({id:f.id,error:{code:-32601,message:'MCP method not supported by this tools bridge'}});return;
      }
      send({id:f.id,result});
    } catch(error) {send({id:f.id,error:{code:[-32601,-32602].includes(error.code)?error.code:-32603,message:'MCP request failed'}});}
    finally {pending.delete(f.id);}
  }
  for await(const line of lines) {
    if(Buffer.byteLength(line)>16*1024*1024) throw new Error('MCP frame too large');
    let frame;try{frame=JSON.parse(line);}catch{send({id:null,error:{code:-32700,message:'Invalid JSON'}});continue;}
    const work=handle(frame);tasks.add(work);void work.finally(()=>tasks.delete(work));
  }
  await close();await Promise.allSettled(tasks);
  }
} catch {await close();if(['--approved-call','--resume-input'].includes(process.argv[3]))process.stdout.write(JSON.stringify({ok:false,sent:false})+'\n');else process.stderr.write('MCP bridge startup/transport failed\n');process.exitCode=1;}
await features.close();
await dispatcher?.close();
