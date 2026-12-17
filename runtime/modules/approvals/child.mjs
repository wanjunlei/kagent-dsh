// ACP owns the root session only. Capture protected child calls at the public
// native tool boundary, before the MCP client or its transport can execute.
import {readFileSync,mkdirSync} from 'node:fs';
import {join} from 'node:path';
import {randomUUID,createHash} from 'node:crypto';
import {writeJSON} from './gate.mjs';

// Pinned dsh 0.2.1-rc.5 MCP naming contract. Resolve from discovery identities,
// including lossy normalization; never parse the public name into a wire name.
export function childMcpName(server,raw) {
  const joined=`mcp__${server}__${raw}`,normalized=joined.replace(/[^A-Za-z0-9_-]/g,'_');
  return normalized===joined && normalized.length<=64 ? normalized : normalized.slice(0,51)+'_'+createHash('sha256').update(server+'\0'+raw).digest('hex').slice(0,12);
}

export function declaredApprovalPath(ctx,owner,nodes) {
  const path=[];let agent=owner;
  while(agent) {
    const h=agent.session.header;
    path.unshift({id:agent.session.id,preset:h.agentPreset??'kagent-root'});
    if(path.length>9)throw new Error('Invalid child approval ancestry');
    if(h.origin!=='subagent')break;
    const parent=ctx.get('agents')?.get(h.parentSession);
    if(!parent || !nodes?.[parent.session.header.agentPreset??'kagent-root']?.children.some(c=>c.preset===h.agentPreset))throw new Error('Child approval has no declared parent');
    agent=parent;
  }
  if(path.length<2 || path[0].preset!=='kagent-root')throw new Error('Child approval has no owned root');
  return path;
}

export function installChildApprovals(ctx,nodes,approvalRoot,continuation=null,programs=null) {
  const routed=new Set();
  ctx.on('tools/pre-execute',async(exec,next)=>{
    const preset=exec.agent?.session.header.agentPreset??'kagent-root';
    const profile=nodes[preset];
    const binding=profile?.approvalServers?.find(s=>exec.name.startsWith('mcp__'+s.name+'__'));
    if(!binding)return next();
    const child=exec.agent?.session.header.origin==='subagent';
    if(!child && exec.parent===undefined)return next();
    const server=binding.name;
    const names=JSON.parse(readFileSync(binding.toolsPath,'utf8')).filter(raw=>childMcpName(server,raw)===exec.name);
    if(names.length!==1)throw new Error('Child MCP discovery identity is unavailable or ambiguous');
    const program=exec.parent!==undefined ? programs?.snapshot(exec) : null;
    if(!exec.callId || exec.parent!==undefined && !program)return {kind:'deny',reason:'MCP approval has no owned program context'};
    const path=child ? declaredApprovalPath(ctx,exec.agent,nodes) : null;
    const active=JSON.parse(readFileSync(join(approvalRoot,'active.json'),'utf8'));
    if(active.native_id!==(child?path[0].id:exec.agent.session.id) || !/^[a-f0-9-]{36}$/.test(active.segment))throw new Error('Child approval belongs to a different root');
    const directory=join(approvalRoot,active.segment);mkdirSync(directory,{recursive:true,mode:0o700});
    writeJSON(join(directory,randomUUID()+'.json'),{version:1,kind:child?'child-mcp':'',segment:active.segment,call_id:exec.callId,...(child?{native_path:path}:{}),server,tool:names[0],arguments:exec.arguments,...(program?{program}:{})});
    if(!exec.signal.aborted)await new Promise(resolve=>exec.signal.addEventListener('abort',resolve,{once:true}));
    return {kind:'cancel'};
  });
  if(!continuation)return;
  // Use the native host protocol, which checks each persisted direct-child
  // catalog and cold-resumes that exact session. No model reconstructs routing.
  ctx.on('agent/request',async({agent,signal},next)=>{
    const i=continuation.native_path.findIndex(p=>p.id===agent.session.id);
    if(i>=0 && (agent.session.header.agentPreset??'kagent-root')!==continuation.native_path[i].preset)throw new Error('Child approval preset changed');
    if(i>=0 && i<continuation.native_path.length-1 && !routed.has(agent.session.id)) {
      routed.add(agent.session.id);
      await ctx.get('subagents').prompt({parentSessionId:agent.session.id,childSessionId:continuation.native_path[i+1].id,
        requestId:continuation.request_id+'-'+i,mode:'continuable',delivery:'queue',content:[{type:'text',text:i===continuation.native_path.length-2 ? continuation.resolution : 'The adapter is delivering a saved approval result to your existing descendant. Wait for that descendant and report its actual result; do not repeat the interrupted operation or create a replacement child.'}]},signal);
    }
    return next();
  });
}
