// Approval interrupts a program. It never checkpoints or replays JavaScript.
import {existsSync,readFileSync,statSync} from 'node:fs';
import {join} from 'node:path';
import {createHash} from 'node:crypto';
import {writeJSON} from './gate.mjs';

export function installPtcApprovals(ctx,policy,replay) {
  const reportOnly=process.env.DSH_KAGENT_PTC_REPORT_ONLY==='1';
  if(reportOnly&&replay)throw new Error('PTC summary cannot execute a private approval replay');
  if(reportOnly){
    const reason='This PTC approval is resolved. Only report its actual result; new tools require a new user message.';
    const requests=new Map();
    // Mask inherited tools for honest model declarations. Scoped registrations
    // still have a monotonic execution guard, including policy short circuits.
    ctx.on('agent/created',({agent})=>{agent.ctx.tools.presentAs('native');agent.ctx.tools.restrict({allow:[]});});
    ctx.tools.guard(()=>reason);
    ctx.on('tools/pre-execute',async()=>({kind:'deny',reason}));
    ctx.systemPrompt.section({name:'kagent:ptc-result-only',order:22,interpolate:false,text:reason});
    ctx.on('llm/stream',(options,next)=>{
      const owner=options.sessionId??options.provider;
      const count=requests.get(owner)??0;requests.set(owner,count+1);
      if(count<2)return next();
      // A noncompliant model must not spin until the whole-turn deadline.
      // This is an adapter notice, never a fabricated tool result or usage.
      return (async function*(){
        const block={type:'text',text:'The approval result is recorded above. The interrupted program was not resumed. Additional operations require a new user message.'};
        yield {type:'block-start',index:0,blockType:'text'};
        yield {type:'text-delta',index:0,text:block.text};
        yield {type:'block-end',index:0,block};yield {type:'finish',reason:{kind:'stop'}};
      })();
    });
  }
  const runs=new Map(),journal=join(policy.approvalRoot,'interrupted-programs.json');
  if(existsSync(journal) && statSync(journal).size>65536)throw new Error('Interrupted program index is invalid');
  const blocked=existsSync(journal)?JSON.parse(readFileSync(journal,'utf8')):{};
  const key=(id,code)=>createHash('sha256').update(id+'\0'+code).digest('hex');
  const canonical=value=>Array.isArray(value)?value.map(canonical):value&&typeof value==='object'?Object.fromEntries(Object.keys(value).sort().map(k=>[k,canonical(value[k])])):value;
  const executionKey=exec=>exec.name==='run_code'?key(exec.agent.session.id,exec.arguments.code):key(exec.agent.session.id,exec.name+'\0'+JSON.stringify(canonical(exec.arguments)));
  if(replay)ctx.on('agent/created',({agent})=>{agent.ctx.tools.presentAs('native');});
  // A monotonic guard also covers policy plugins which skip next().
  ctx.tools.guard(exec=>exec.agent&&Object.hasOwn(blocked,executionKey(exec)) ? 'This interrupted outer tool cannot be replayed; continue from its recorded operation results' : undefined);
  ctx.on('tools/pre-execute',async(exec,next)=>{
    if(!exec.agent)return next();
    if(exec.name==='run_code' && Buffer.byteLength(exec.arguments.code,'utf8')>256*1024)return {kind:'deny',reason:'Approval-aware programs are limited to 256 KiB'};
    if(Buffer.byteLength(JSON.stringify(exec.arguments))>256*1024)return {kind:'deny',reason:'Approval-aware tool arguments exceed 256 KiB'};
    if(Object.hasOwn(blocked,executionKey(exec)))return {kind:'deny',reason:'An interrupted tool must not be replayed'};
    if(exec.parent!==undefined){
      const parent=runs.get(exec.parent);
      if(!parent || parent.exec.agent!==exec.agent || parent.exec.rootCallId!==exec.rootCallId)return {kind:'deny',reason:'Nested execution has no owned parent'};
      if(parent.depth>=64)return {kind:'deny',reason:'Nested approval depth exceeds 64'};
      parent.calls.set(exec.callId,{call_id:exec.callId,name:exec.name,arguments:exec.arguments});
      runs.set(exec.token,{exec,calls:new Map(),depth:parent.depth+1});
    }else runs.set(exec.token,{exec,calls:new Map(),depth:1});
    return next();
  });
  ctx.on('tools/result',(exec,result)=>{
    if(exec.parent!==undefined){const call=runs.get(exec.parent)?.calls.get(exec.callId);if(call)call.result={isError:result.isError,content:result.content};}
    runs.delete(exec.token);
  });
  return {
    interruptOwners(ids){
      const owners=new Set(ids);
      for(const run of runs.values())if(owners.has(run.exec.agent?.session.id)){
        const hash=executionKey(run.exec);
        if(!Object.hasOwn(blocked,hash)&&Object.keys(blocked).length>=256)throw new Error('Interrupted program index is full');
        blocked[hash]=true;
      }
      writeJSON(journal,blocked);
    },
    snapshot(exec) {
      if(exec.parent===undefined)return null;
      const chain=[];let current=exec;
      while(current.parent!==undefined){
        const run=runs.get(current.parent);
        if(!run || run.exec.agent!==exec.agent || exec.rootCallId!==run.exec.rootCallId || chain.some(r=>r.exec.token===run.exec.token) || chain.length>=64)throw new Error('Approval has no owned outer tool ancestry');
        chain.unshift(run);current=run.exec;
      }
      const run=chain[0],frames=chain.map((item,i)=>{
        const pending=i+1<chain.length?chain[i+1].exec.callId:exec.callId;
        const completed=[...item.calls.values()].filter(c=>c.call_id!==pending);
        return {tool:item.exec.name,call_id:item.exec.callId,arguments:item.exec.arguments,pending_call_id:pending,completed};
      });
      const completed=frames[0].completed;
      const unsafe=frames.some(f=>f.completed.length>128||f.completed.some(c=>!c.result||c.result.isError))||Object.keys(blocked).length+chain.length>256;
      const version=chain.length>1?3:run.exec.name==='run_code'?1:2;
      const program={version,...(version!==1?{tool:run.exec.name,pending_call_id:exec.callId}:{}),call_id:run.exec.callId,native_id:exec.agent.session.id,arguments:run.exec.arguments,completed,unsafe,...(version===3?{frames}:{})};
      if(Buffer.byteLength(JSON.stringify(program),'utf8')>4*1024*1024)throw new Error('Interrupted program journal exceeds 4 MiB');
      for(const item of chain)blocked[executionKey(item.exec)]=true;
      writeJSON(journal,blocked);
      return program;
    },
  };
}
