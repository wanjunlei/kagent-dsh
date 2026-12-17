// Native approval saves actions, never live permission RPCs or process state.
import {readFileSync,mkdirSync} from 'node:fs';
import {join} from 'node:path';
import {randomUUID,createHash} from 'node:crypto';
import {isDeepStrictEqual} from 'node:util';
import {declaredApprovalPath} from './child.mjs';
import {writeJSON} from './gate.mjs';

export function installNativeApprovals(ctx,policy,replay=null,nodes=null,programs=null) {
  const names=new Set(policy.tools??[]),authorized=new Set(),observed=new Map();
  let executed=false,probeExecuted=false,stage=0;
  if(names.size===0) {if(replay)throw new Error('Native approval policy is disabled');return;}
  ctx.on('fs/observed',(target,observation,actor)=>{
    const owner=actor?.agent?.session.id;
    if(owner) {if(!observed.has(owner))observed.set(owner,new Map());observed.get(owner).set(target.targetKey,observation);}
  });
  async function fileState(exec,requireObservation) {
    if(!['write','edit','publish_image'].includes(exec.name))return null;
    const target=await ctx.fs.resolve(exec.arguments.file_path,{cwd:await ctx.workingDirectory.ensure(exec.agent,exec.signal),signal:exec.signal});
    const info=await ctx.fs.stat(target,exec.signal);
    const prior=observed.get(exec.agent.session.id)?.get(target.targetKey);
    if(!info)return {target_key:target.targetKey,present:false};
    if(info.type!=='file' || info.size>8*1024*1024)throw new Error('Native approval requires a text file of at most 8 MiB');
    if(exec.name==='publish_image' && info.size>4*1024*1024)throw new Error('Published image exceeds 4 MiB');
    if(requireObservation && exec.name!=='publish_image' && (prior?.kind!=='present' || prior.version!==info.version))throw new Error('Read this file again before requesting approval; its observation is missing or stale');
    const text=exec.name==='publish_image'?await ctx.fs.readBytes(target,exec.signal,4*1024*1024):await ctx.fs.readText(target,exec.signal);
    if((await ctx.fs.stat(target,exec.signal))?.version!==info.version)throw new Error('File changed while preparing its approval');
    return {target_key:target.targetKey,present:true,content_sha256:createHash('sha256').update(text).digest('hex')};
  }
  if(replay) {
    if(replay.version!==1 || !names.has(replay.tool) || !replay.native_id || !replay.call_id)throw new Error('Invalid native approval execution');
    if(['write','edit','publish_image'].includes(replay.tool) && (!replay.file_state || typeof replay.file_state.present!=='boolean' || typeof replay.file_state.target_key!=='string' || replay.file_state.present && !/^[a-f0-9]{64}$/.test(replay.file_state.content_sha256)))throw new Error('Native file approval has no valid precondition');
    if(replay.native_path) {
      let called=false,reported=false;
      ctx.on('session/event',(session,event)=>{
        if(session.id!==replay.native_id)return;
        if(event.type==='tool/call' && event.data.callId===replay.call_id) {
          if(called || event.data.name!==replay.tool || !isDeepStrictEqual(JSON.parse(event.data.arguments),replay.arguments))throw new Error('Private child execution identity changed');
          called=true;
        }
        if(event.type==='tool/result' && event.data.message.toolCallId===replay.call_id) {
          if(!called || reported)throw new Error('Private child execution result identity changed');
          reported=true;
          writeJSON(replay.result_path,{version:1,native_id:session.id,call_id:replay.call_id,tool:replay.tool,arguments:replay.arguments,
            result:{isError:event.data.message.isError===true,content:event.data.message.content}});
        }
      });
    }
    // The first stream(s) supply only the saved operation and its read probe.
    // All execute through dsh's real tool registry and enter native history;
    // no provider is asked to reconstruct the approved action.
    ctx.on('llm/stream',(options)=> (async function*(){
      if(replay.native_path && options.provider!==replay.native_path.at(-1).preset) {yield {type:'finish',reason:{kind:'stop'}};return;}
      const needsProbe=['write','edit'].includes(replay.tool)&&replay.file_state?.present;
      const probe=stage===0 && needsProbe;
      if(stage===0 || stage===1 && needsProbe) {
        stage++;
        const block={type:'tool-call',id:replay.call_id+(probe?'-read':''),name:probe?'read':replay.tool,arguments:JSON.stringify(probe?{file_path:replay.arguments.file_path}:replay.arguments)};
        yield {type:'block-start',index:0,blockType:'tool-call'};
        yield {type:'tool-call-delta',index:0,id:block.id,name:block.name,argumentsDelta:block.arguments};
        yield {type:'block-end',index:0,block};
        yield {type:'finish',reason:{kind:'tool-calls'}};
      } else yield {type:'finish',reason:{kind:'stop'}};
    })());
  }
  // A different pre-execute policy cannot bypass this guard by skipping next().
  ctx.tools.guard(exec=> (replay || names.has(exec.name)) && !authorized.has(exec.token) ? 'Native operation has no exact approval grant' : undefined);
  ctx.on('tools/pre-execute',async(exec,next)=>{
    if(replay) {
      if(exec.agent?.session.id!==replay.native_id || exec.parent!==undefined)return {kind:'deny',reason:'Native approval belongs to one exact session'};
      const probe=exec.callId===replay.call_id+'-read' && exec.name==='read' && !probeExecuted && !executed && replay.file_state?.present && isDeepStrictEqual(exec.arguments,{file_path:replay.arguments.file_path});
      if(!probe && (executed || exec.callId!==replay.call_id || exec.name!==replay.tool || !isDeepStrictEqual(exec.arguments,replay.arguments)))return {kind:'deny',reason:'Native approval authorizes exactly one saved operation'};
      if(['write','edit','publish_image'].includes(replay.tool)) {
        const state=await fileState(probe?{...exec,name:replay.tool}:exec,!probe && replay.file_state.present);
        if(!isDeepStrictEqual(state,replay.file_state))return {kind:'deny',reason:'File changed while awaiting approval; request a new approval'};
      }
      if(probe)probeExecuted=true;else executed=true;
      authorized.add(exec.token);return next();
    }
    if(!names.has(exec.name))return next();
    if(!exec.agent || !exec.callId)return {kind:'deny',reason:'Native approval requires an owned root call'};
    const child=exec.agent.session.header.origin==='subagent';
    const path=child ? declaredApprovalPath(ctx,exec.agent,nodes) : null;
    const state=await fileState(exec,true);
    const program=exec.parent!==undefined ? programs?.snapshot(exec) : null;
    if(exec.parent!==undefined && !program)return {kind:'deny',reason:'Native approval has no owned program context'};
    const active=JSON.parse(readFileSync(join(policy.approvalRoot,'active.json'),'utf8'));
    if((child ? path[0].id : exec.agent.session.id)!==active.native_id || !/^[a-f0-9-]{36}$/.test(active.segment))throw new Error('Invalid native approval segment');
    const directory=join(policy.approvalRoot,active.segment);mkdirSync(directory,{recursive:true,mode:0o700});
    writeJSON(join(directory,randomUUID()+'.json'),{version:1,kind:child?'child-native':'native',call_id:exec.callId,segment:active.segment,server:child?'@native:'+path.at(-1).preset:'@native',tool:exec.name,arguments:exec.arguments,file_state:state,...(child?{native_path:path}:{}),...(program?{program}:{})});
    if(!exec.signal.aborted)await new Promise(resolve=>exec.signal.addEventListener('abort',resolve,{once:true}));
    return {kind:'cancel'};
  });
}
