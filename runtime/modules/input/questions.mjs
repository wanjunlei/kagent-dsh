// Native timed questions survive process exit in DSH's own session projection.
import * as AskUser from '@deepseek-ai/dsh-tool-ask-user';
import {readFileSync, mkdirSync} from 'node:fs';
import {join} from 'node:path';
import {writeJSON} from '../approvals/gate.mjs';
import {declaredApprovalPath} from '../approvals/child.mjs';
import {createUserMessage} from '@deepseek-ai/dsh-llm';

export function validateQuestions(questions) {
  if(!Array.isArray(questions)||questions.length<1||questions.length>8)throw new Error('Ask between one and eight questions');
  const ids=new Set();
  const text=(value,max)=>typeof value==='string'&&value.trim().length>0&&Buffer.byteLength(value)<=max;
  for(const q of questions){
    if(!q||!text(q.id,128)||ids.has(q.id)||!text(q.question,8192)||q.header!==undefined&&!text(q.header,512)||
       q.multi_select!==undefined&&typeof q.multi_select!=='boolean')throw new Error('Invalid or duplicate user question');
    ids.add(q.id);
    if(q.options!==undefined){
      if(!Array.isArray(q.options)||q.options.length>32)throw new Error('Invalid user question choices');
      const labels=new Set();
      for(const option of q.options){
        if(!option||!text(option.label,512)||labels.has(option.label)||option.description!==undefined&&!text(option.description,2048))throw new Error('Invalid or duplicate user question choice');
        labels.add(option.label);
      }
    }
  }
  if(Buffer.byteLength(JSON.stringify(questions))>65536)throw new Error('User questions exceed 64 KiB');
  return questions;
}

export function installUserQuestions(ctx, root, enabled, reply=null, nodes=null, programRegistry=()=>null) {
  if(!enabled){if(reply)throw new Error('Native user questions are disabled');return;}
  let active=null, owner=null, replied=false, committed=false;
  const calls=new Map(),routed=new Set();
  const target=()=>reply?.target_id??reply?.native_id;
  function persist(agent,callId,questions,extra={}){
    const segment=JSON.parse(readFileSync(join(root,'../approval/active.json'),'utf8'));
    if(segment.native_id!==owner?.session.id||!/^[a-f0-9-]{36}$/.test(segment.segment))throw new Error('Invalid native question segment');
    const directory=join(root,segment.segment);mkdirSync(directory,{mode:0o700,recursive:true});
    const normalized=questions.map(q=>({id:q.id,question:q.question,...(q.header!==undefined?{header:q.header}:{}),
      ...(q.multi_select!==undefined?{multi_select:q.multi_select}:{}),...(q.options!==undefined?{options:q.options.map(o=>({label:o.label,...(o.description!==undefined?{description:o.description}:{})}))}:{})}));
    writeJSON(join(directory,'question.json'),{version:1,segment:segment.segment,native_id:owner.session.id,target_id:agent.session.id,call_id:callId,questions:normalized,...extra});
  }
  ctx.on('agent/created',async({agent})=>{
    const roots=ctx.get?.('agents')?.roots?.();
    const isRoot=roots?roots.includes(agent):agent.session.header.origin!=='subagent';
    if(isRoot){if(owner)throw new Error('User questions require one live root');owner=agent;}
    else if(!nodes)return;
    await agent.ctx.plugin(AskUser,{mode:'timed',timeout:1});
  });
  ctx.tools.guard(exec=>active&&!(exec.name==='ask_user_question'&&exec.callId===active.callId) ? 'Answer the pending user questions before another tool operation' : undefined);
  ctx.on('tools/pre-execute',async(exec,next)=>{
    if(exec.name!=='ask_user_question')return next();
    if(!exec.agent||active)return {kind:'deny',reason:'Only one owned question batch may wait at a time'};
    let path=null,program=null;
    try{
      validateQuestions(exec.arguments.questions);
      if(exec.arguments.timeout!==undefined&&exec.arguments.timeout!==1)throw new Error('Omit timeout or set it to 1; the platform owns the durable wait');
      if(exec.agent!==owner){if(!nodes)throw new Error('Child questions require declared ownership');path=declaredApprovalPath(ctx,exec.agent,nodes);}
      if(exec.parent!==undefined){program=programRegistry()?.snapshot(exec);if(!program||program.unsafe)throw new Error('Question has no safe owned program context');}
    }catch(error){return {kind:'deny',reason:error.message};}
    active={callId:exec.callId,agent:exec.agent};
    if(path||program){
      // This is an adapter-owned wait before dispatch. The stock service only
      // accepts a live runtime root. Cancellation records the real interrupted
      // call; the later human answer is a new native user message, not a tool result.
      programRegistry()?.interruptOwners?.((path??[{id:exec.agent.session.id}]).map(node=>node.id));
      persist(exec.agent,exec.callId,exec.arguments.questions,{adapter_owned:true,...(path?{native_path:path}:{}),...(program?{program}:{})});
      if(!exec.signal.aborted)await new Promise(resolve=>exec.signal.addEventListener('abort',resolve,{once:true}));
      return {kind:'cancel'};
    }
    return next();
  });
  ctx.on('agent/request',async({agent,signal},next)=>{
    if(active){if(!signal.aborted)await new Promise(resolve=>signal.addEventListener('abort',resolve,{once:true}));signal.throwIfAborted();}
    if(reply?.native_path?.length){
      const i=reply.native_path.findIndex(p=>p.id===agent.session.id);
      if(i>=0&&(agent.session.header.agentPreset??'kagent-root')!==reply.native_path[i].preset)throw new Error('Question child preset changed');
      if(i>=0&&i<reply.native_path.length-1&&!routed.has(agent.session.id)){
        routed.add(agent.session.id);
        await ctx.get('subagents').prompt({parentSessionId:agent.session.id,childSessionId:reply.native_path[i+1].id,
          requestId:reply.request_id+'-'+i,mode:'continuable',delivery:'queue',content:[{type:'text',text:'The adapter is delivering the user answer to your existing descendant. Use the supplied answer and native history; do not recreate a child or repeat the interrupted question/program.'}]},signal);
      }
    }
    return next();
  });
  ctx.on('agent/pre-step',async({agent},next)=>{
    if(agent.session.id===target()&&reply&&!replied){
      if(reply.version!==1||!reply.call_id)throw new Error('Invalid question reply ownership');
      replied=true;
      if(reply.adapter_owned){
        agent.steer(createUserMessage({source:{kind:'user-question-reply',callId:reply.call_id,outcome:'answered'},content:[{type:'text',text:JSON.stringify({kind:'answer_to_pending_question',tool:'ask_user_question',callId:reply.call_id,questions:reply.questions,answers:reply.answers,interrupted_program:!!reply.program})}]}));
      }else if(!ctx.userQuestions.answer(owner,reply.call_id,{answers:reply.answers}))throw new Error('Native question is no longer pending');
    }
    return next();
  });
  // Only the answer owner's internal step is empty. Ancestors may continue
  // waiting for their existing child through the native host protocol.
  ctx.on('llm/stream',(options,next)=>reply&&!committed&&(!reply.adapter_owned||options.sessionId===target()) ? (async function*(){yield {type:'finish',reason:{kind:'stop'}};})() : next());
  ctx.systemPrompt.section({name:'kagent:user-questions',order:21,interpolate:false,
    text:()=> 'Use ask_user_question for missing user input. Omit timeout or set timeout to 1. The platform parks this task until the user answers. Ask one batch at a time. In a child or run_code, asking interrupts the operation before dispatch; the user answer will be a later native user message. Never replay an interrupted program.'});
  ctx.on('session/event',(session,event)=>{
    if(reply&&session.id===target()&&event.type==='user/message'&&event.data.source.kind==='user-question-reply'&&event.data.source.callId===reply.call_id){
      if(committed)throw new Error('Native question answer committed twice');committed=true;
      writeJSON(reply.ack_path,{version:1,native_id:reply.native_id,target_id:session.id,call_id:reply.call_id});
    }
    if(session!==owner?.session)return;
    if(event.type==='tool/call'&&event.data.name==='ask_user_question')calls.set(event.data.callId,JSON.parse(event.data.arguments));
    if(event.type!=='tool/result'||event.data.message.toolCallId!==active?.callId)return;
    const result=event.data.message;if(result.isError)throw new Error('Native question did not reach a durable pending result');
    const value=JSON.parse(result.content.filter(c=>c.type==='text').map(c=>c.text).join(''));
    if(value.pending!==true||value.callId!==active.callId)throw new Error('Native question did not return its own pending identity');
    const args=calls.get(active.callId);validateQuestions(args?.questions);persist(owner,active.callId,args.questions);
  });
}
