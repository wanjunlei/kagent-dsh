// Translate declared Claude plugin hooks at awaited, public DSH lifecycle seams.
// Hook processes share this Actor and are always joined before it can sleep.
import {readFileSync,readdirSync,lstatSync,mkdirSync,writeFileSync} from 'node:fs';
import {join,relative,dirname} from 'node:path';
import {createHash,randomUUID} from 'node:crypto';
import {BlockAssembler,createUserMessage} from '@deepseek-ai/dsh-llm';
import {profileFor} from '../agents/shared.mjs';
import {writeJSON} from '../approvals/gate.mjs';

export function pluginTreeHash(root){
 const hash=createHash('sha256');let count=0,total=0;
 function walk(folder){for(const name of readdirSync(folder).sort()){
  const path=join(folder,name),info=lstatSync(path);if(info.isDirectory()){if(name!=='.git')walk(path);continue;}
  if(!info.isFile()||++count>8192||(total+=info.size)>64*1048576||info.size>4*1048576)throw new Error('Claude plugin package changed or exceeds bounds');
  hash.update(relative(root,path).split('\\').join('/')+'\0'+createHash('sha256').update(readFileSync(path)).digest('hex')+'\n');
 }}walk(root);return hash.digest('hex');
}
const aliases={bash:'Bash',read:'Read',write:'Write',edit:'Edit',grep:'Grep',glob:'Glob',web_fetch:'WebFetch',web_search:'WebSearch',todo_write:'TodoWrite',skill:'Skill',ask_user_question:'AskUserQuestion'};
const context=(event,text)=>createUserMessage({source:{kind:'kagent-hook',form:'notice',event},content:[{type:'text',text}]});
const hookEvaluators=new WeakSet();

export async function executeHook(scope,plugin,hook,input,signal,activeAgent){
 const effective=AbortSignal.any([...(signal?[signal]:[]),AbortSignal.timeout((hook.timeout||30)*1000)]);effective.throwIfAborted();
 let text='';
 if(hook.type==='command'){
  const runtime=scope.get('subprocess');if(!runtime)throw new Error('Hook subprocess service is unavailable');
  const shell=await runtime.resolveExecutable('/bin/sh',undefined,effective);
  const handle=runtime.spawn({argv:[shell,'-c',hook.command],cwd:input.cwd,signal:effective,graceMs:1000,env:{CLAUDE_PLUGIN_ROOT:plugin.root,CLAUDE_PROJECT_DIR:input.cwd},stdio:{stdin:'pipe',stdout:{maxBytes:65536},stderr:{maxBytes:8192}}});
  handle.stdin.on('error',()=>{});handle.stdin.end(JSON.stringify(input));const result=await handle.done;effective.throwIfAborted();
  const output=handle.collected.stdout.readFrom(0),errors=handle.collected.stderr.readFrom(0);
  if(output.lossy||errors.lossy)throw new Error('Hook output exceeded its bound');
  if(result.exitCode===2)return {decision:'block',reason:errors.text||'Hook blocked the operation'};
  if(result.exitCode!==0)throw new Error('Hook command did not settle successfully');text=output.text;
 }else if(hook.type==='http'){
  const headers={'content-type':'application/json'};
  for(const [name,value] of Object.entries(hook.headers??{}))headers[name]=value.replace(/\$\{([A-Za-z_][A-Za-z0-9_]*)\}/g,(_all,key)=>{
   if(!hook.allowedEnvVars?.includes(key))throw new Error('HTTP hook environment reference is not explicitly allowed');return process.env[key]??'';
  });
  const result=await fetch(hook.url,{method:'POST',headers,body:JSON.stringify(input),redirect:'error',signal:effective});
  if(!result.ok)throw new Error('HTTP hook failed');
  const reader=result.body.getReader();let total=0;const pieces=[];
  try{for(;;){const {done,value}=await reader.read();if(done)break;total+=value.length;if(total>65536)throw new Error('HTTP hook output exceeds 64 KiB');pieces.push(value);}}finally{await reader.cancel();}
  text=Buffer.concat(pieces).toString('utf8');
 }else if(hook.type==='prompt'||hook.type==='agent'){
  const agent=activeAgent??scope.get('agent');
  if(!agent)throw new Error('Prompt hook requires an active native Agent');
  const route=agent.session.requestHeader()?.config??agent.options,assembler=new BlockAssembler();
  const prompt=hook.prompt.includes('$ARGUMENTS')?hook.prompt.replaceAll('$ARGUMENTS',JSON.stringify(input)):hook.prompt+'\n'+JSON.stringify(input);
  if(hook.type==='agent'){
   const registry=scope.get('agents');if(!registry)throw new Error('Native hook Agent factory is unavailable');
   const allowed=new Set(['read','grep','glob']),maxSteps=hook.maxSteps||8;let steps=0;
   const handle=await registry.create({sessionId:randomUUID(),parentAgent:agent,meta:{cwd:input.cwd,origin:'subagent',parentSession:agent.session.id,agentPreset:agent.session.header.agentPreset??'kagent-root'},agentOptions:{provider:route.provider,model:route.model,maxTokens:1024},signal:effective,
    setup(agentCtx,child){hookEvaluators.add(child);const tools=agentCtx.get('tools');tools.presentAs('native');tools.restrict({allow:[...allowed]});tools.guard(exec=>allowed.has(exec.name)?undefined:'Hook evaluation permits read-only tools only');agentCtx.on('agent/pre-step',async(_payload,next)=>{if(++steps>maxSteps)throw new Error('Hook Agent exceeded its step budget');return next();});}
   });
   const abort=()=>handle.agent.cancel({kind:'hook',reason:'Hook evaluation was cancelled'});effective.addEventListener('abort',abort,{once:true});
   try{
    effective.throwIfAborted();handle.agent.steer(context('HookEvaluation','Evaluate this hook using only the provided data and read-only workspace tools. Return JSON {"ok":true} or {"ok":false,"reason":"..."}.\n'+prompt));
    await handle.agent.whenIdle();effective.throwIfAborted();
    const message=handle.agent.session.deriveMessages().findLast(m=>m.role==='assistant');
    const text=message?.content.filter(b=>b.type==='text').map(b=>b.text).join('')??'';
    const output=JSON.parse(text);if(typeof output.ok!=='boolean')throw new Error('Hook Agent did not produce a boolean ok');
    return output.ok?{}:{decision:'block',reason:output.reason||'Hook Agent blocked the operation'};
   }finally{effective.removeEventListener('abort',abort);await handle.dispose();}
  }
  const options={provider:route.provider,model:route.model,sessionId:agent.session.id,messages:[{role:'user',content:[{type:'text',text:'Evaluate this hook using the supplied data only. Return JSON {"ok":true} or {"ok":false,"reason":"..."}. Do not call tools.\n'+prompt}]}],maxTokens:1024,signal:effective};
  const llm=scope.get('llm');if(!llm)throw new Error('Hook model service is unavailable');
  for await(const chunk of llm.stream(options))assembler.push(chunk);
  if(!['stop'].includes(assembler.finish.kind)||assembler.blocks().some(b=>b.type==='tool-call'))throw new Error('Prompt hook did not complete');
  text=assembler.blocks().filter(b=>b.type==='text').map(b=>b.text).join('');
  const output=JSON.parse(text);if(typeof output.ok!=='boolean')throw new Error('Prompt hook must return a boolean ok');
  return output.ok?{}:{decision:'block',reason:output.reason||'Prompt hook blocked the operation'};
 }else throw new Error('Unsupported hook handler');
 if(!text.trim())return {};
 // Plain command stdout is context only for the events which allow it.
 if(!text.trim().startsWith('{'))return {stdout:text};
 const result=JSON.parse(text);if(!result||typeof result!=='object'||Array.isArray(result))throw new Error('Invalid hook JSON');return result;
}

export function installClaudeHooks(ctx,nodes,policy){
 ctx.on('agent/created',async({agent,source,signal})=>{
  if(hookEvaluators.has(agent))return;
  const plugins=profileFor(agent,nodes).claudePlugins??[];if(!plugins.length)return;
  for(const plugin of plugins)if(pluginTreeHash(plugin.root)!==plugin.sha256)throw new Error('Claude plugin package identity changed');
  const scope=agent.ctx;let stopBlocked=false,submitted=new Set(),background=[];
  const ownedCwd=await ctx.workingDirectory.ensure(agent,signal);
  const cycle=process.env.DSH_KAGENT_HOOK_RUN;
  if(cycle&&!/^[a-f0-9-]{36}$/.test(cycle))throw new Error('Invalid hook lifecycle cycle');
  const cycleDirectory=cycle?join(dirname(process.env.DSH_KAGENT_INSTRUCTIONS_FILE),'hooks/cycles',cycle):null;
  if(cycleDirectory)mkdirSync(cycleDirectory,{recursive:true,mode:0o700});
  const receipt=cycleDirectory?join(cycleDirectory,agent.session.id+'.json'):null;
  const state={version:1,native_id:agent.session.id,preset:agent.session.header.agentPreset??'kagent-root',phase:'active'};
  if(receipt)writeJSON(receipt,state);
  async function run(event,details={},abort=signal){
   const cwd=ownedCwd,base=dirname(process.env.DSH_KAGENT_INSTRUCTIONS_FILE),folder=join(base,'hooks/transcripts');mkdirSync(folder,{recursive:true,mode:0o700});
   const transcript=join(folder,agent.session.id+'.jsonl');
   writeFileSync(transcript,agent.session.deriveMessages().map(message=>JSON.stringify({type:message.role,sessionId:agent.session.id,uuid:message.id,message})).join('\n')+'\n',{mode:0o600});
   const input={session_id:agent.session.id,transcript_path:transcript,cwd,permission_mode:'default',hook_event_name:event,...details};
   const contexts=[];
   for(const plugin of plugins)for(const rule of plugin.hooks[event]??[]){
    const subject=details.tool_name??details.source??details.reason??details.agent_type??'';
    if(rule.matcher&&rule.matcher!=='*'&&!new RegExp(rule.matcher).test(subject))continue;
    for(const hook of rule.hooks){
     // Private exact-operation replay does not make model decisions again.
     // Its original hook policy and plugin identities are already pinned.
     if(process.env.DSH_KAGENT_NATIVE_REPLAY_FILE&&['prompt','agent'].includes(hook.type))continue;
     if(hook.async){
      // Async is relative to the foreground tool, never to Actor shutdown.
      background.push(executeHook(ctx,plugin,hook,input,AbortSignal.timeout((hook.timeout||30)*1000),agent).then(()=>({ok:true}),()=>({ok:false})));
      continue;
     }
     const result=await executeHook(ctx,plugin,{...hook,maxSteps:policy.hookAgentMaxSteps||8},input,abort,agent),specific=result.hookSpecificOutput??{};
     if(specific.updatedInput!==undefined)throw new Error('Hook updatedInput requires a new explicit tool call; native execution identity is immutable');
     if(specific.hookEventName&&specific.hookEventName!==event)throw new Error('Hook response event mismatch');
     if(result.continue===false||result.decision==='block'||specific.permissionDecision==='deny')return {blocked:true,reason:result.stopReason||result.reason||specific.permissionDecisionReason||'Hook blocked the operation',contexts};
     if(specific.permissionDecision==='ask'&&!policy.tools?.includes(details.native_tool_name))return {blocked:true,reason:'Hook requests durable approval: configure this tool in DSH_NATIVE_APPROVAL_TOOLS',contexts};
     if(specific.additionalContext)contexts.push(context(event,String(specific.additionalContext)));
     if(result.stdout&&['SessionStart','UserPromptSubmit'].includes(event))contexts.push(context(event,result.stdout));
    }
   }
   return {blocked:false,contexts};
  }
  // The native factory can contain teardown errors. A separate receipt lets
  // the Go owner reject a clean boundary when any hook failed to settle.
  scope.effect(()=>async()=>{
   try{await run('SessionEnd',{reason:'other'},AbortSignal.timeout(30000));const outcomes=await Promise.all(background);if(outcomes.some(o=>!o.ok))throw new Error('Async hook did not settle successfully');if(receipt)writeJSON(receipt,{...state,phase:'complete'});}
   catch(error){if(receipt)writeJSON(receipt,{...state,phase:'failed'});throw error;}
  });
  const started=await run('SessionStart',{source},signal);if(started.blocked)throw new Error(started.reason);
  if(agent.session.header.origin==='subagent'){const result=await run('SubagentStart',{agent_id:agent.session.id,agent_type:agent.session.header.agentPreset??'subagent'},signal);started.contexts.push(...result.contexts);if(result.blocked)throw new Error(result.reason);}
  let startupContexts=started.contexts;
  scope.on('agent/pre-step',async(payload,next)=>{
   const batch=payload.messages.filter(message=>message.source.kind==='user'&&!submitted.has(message.id));
   const extras=startupContexts;startupContexts=[];
   for(const message of batch){const result=await run('UserPromptSubmit',{prompt:message.content.filter(b=>b.type==='text').map(b=>b.text).join('\n')},payload.signal);submitted.add(message.id);if(result.blocked)return {kind:'reject'};extras.push(...result.contexts);}
   const result=await next();return result.kind==='enter'?{...result,messages:[...result.messages,...extras]}:result;
  });
  scope.on('tools/pre-execute',async(exec,next)=>{
   const details={tool_name:aliases[exec.name]??exec.name,native_tool_name:exec.name,tool_input:exec.arguments,tool_use_id:exec.callId};
   const before=await run('PreToolUse',details,exec.signal);if(before.blocked)return {kind:'deny',reason:before.reason};
   const permission=policy.tools?.includes(exec.name)?await run('PermissionRequest',details,exec.signal):{blocked:false,contexts:[]};
   if(permission.blocked)return {kind:'deny',reason:permission.reason};
   for(const message of [...before.contexts,...permission.contexts])agent.steer(message);
   return next();
  });
  scope.on('tools/post-execute',async(exec,result,next)=>{
   const hook=await run(result.isError?'PostToolUseFailure':'PostToolUse',{tool_name:aliases[exec.name]??exec.name,native_tool_name:exec.name,tool_input:exec.arguments,tool_use_id:exec.callId,...(result.isError?{error:result.content}:{tool_response:result.content})},exec.signal);
   if(hook.blocked)return {kind:'block',feedback:[{type:'text',text:hook.reason}],additionalContexts:hook.contexts};
   const decision=await next();return {...decision,additionalContexts:[...(decision.additionalContexts??[]),...hook.contexts]};
  });
  scope.on('agent/turn-stopping',async({signal:abort})=>{
   const event=agent.session.header.origin==='subagent'?'SubagentStop':'Stop';
   const result=await run(event,{stop_hook_active:stopBlocked,agent_id:agent.session.id},abort);
   for(const message of result.contexts)agent.steer(message);
   if(result.blocked){if(stopBlocked)throw new Error('Stop hook repeatedly blocked completion');stopBlocked=true;agent.steer(context(event,result.reason));}
   else stopBlocked=false;
  });
 });
}
