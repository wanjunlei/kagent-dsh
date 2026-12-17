// Durable upstream input waits belong to the Actor, not to a live network RPC.
import {readFileSync,mkdirSync,existsSync} from 'node:fs';import {join} from 'node:path';
import {writeJSON} from '../approvals/gate.mjs';import {declaredApprovalPath} from '../approvals/child.mjs';
function mcpMarker(value,depth=0){
 if(depth>8)return null;
 if(typeof value==='string'){if(value.length<=4194304){try{return mcpMarker(JSON.parse(value),depth+1);}catch{}}return null;}
 if(Array.isArray(value)){for(const item of value){const found=mcpMarker(item,depth+1);if(found)return found;}return null;}
 if(value&&typeof value==='object'){
  if(value.kind==='kagent_mcp_input_required')return value;
  for(const key of ['content','structuredContent','contents','text','value','result']){const found=mcpMarker(value[key],depth+1);if(found)return found;}
 }return null;
}
export function installExternalInputs(ctx,nodes,directory,programs){
 let active=null;
 function persist(gate){
  const owner=JSON.parse(readFileSync(join(directory,'approval/active.json'),'utf8'));
  if(!/^[a-f0-9-]{36}$/.test(owner.segment)||(gate.native_path?.[0]?.id??gate.target_id)!==owner.native_id)throw new Error('External input root ownership changed');
  const folder=join(directory,'external',owner.segment);mkdirSync(folder,{recursive:true,mode:0o700});const path=join(folder,'gate.json');
  if(existsSync(path))throw new Error('Only one external input request may park at a time');
  writeJSON(path,{version:1,segment:owner.segment,native_id:owner.native_id,...gate});
 }
 async function capture(exec,result,kind){
  if(active)throw new Error('Resolve the pending external input before another upstream wait');
  const path=exec.agent.session.header.origin==='subagent'?declaredApprovalPath(ctx,exec.agent,nodes):null;
  const program=exec.parent!==undefined?programs.snapshot(exec):null;if(program?.unsafe)throw new Error('Upstream wait has an uncertain outer tool prefix');
  active={kind,target_id:exec.agent.session.id,call_id:exec.callId,tool:exec.name,result,...(kind==='mcp'?{server:result.server}:{}),...(path?{native_path:path}:{}),...(program?{program}:{})};
  programs.interruptOwners((path??[{id:exec.agent.session.id}]).map(p=>p.id));
  if(program){persist(active);if(!exec.signal.aborted)await new Promise(resolve=>exec.signal.addEventListener('abort',resolve,{once:true}));exec.signal.throwIfAborted();}
 }
 ctx.on('agent/request',async({signal},next)=>{if(active){if(!signal.aborted)await new Promise(resolve=>signal.addEventListener('abort',resolve,{once:true}));signal.throwIfAborted();}return next();});
 ctx.on('session/event',(session,event)=>{
  if(!active||active.program||session.id!==active.target_id||event.type!=='tool/result'||event.data.message.toolCallId!==active.call_id)return;
  if(event.data.message.isError)throw new Error('Upstream input did not reach a durable native result');persist(active);
 });
 ctx.on('tools/execute',async(exec,next)=>{
  const result=await next();
  if(exec.agent&&/^(?:mcp_|read_mcp_resource$)/.test(exec.name)&&!result.isError){const pending=mcpMarker(result);if(pending)await capture(exec,pending,'mcp');}
  return result;
 });
 return {async remote(exec,result){
  if(result.status!=='input-required')return result;
  if(!result.hitl||!result.task_id||result.hitl.task_id!==result.task_id||result.hitl.context_id!==result.subagent_session_id)throw new Error('Remote task requested input without a valid correlated HITL extension');
  await capture(exec,result,'remote');return result;
 }};
}
