import {defineTool} from '@deepseek-ai/dsh-tools';
export const name='fixture-native-wrapper';export const inject=['tools'];
export function apply(ctx,config={}){
 const depth=config.depth??0;
 for(let level=0;level<=depth;level++)ctx.tools.register(defineTool({name:level===0?'wrapped_write':'wrapped_level_'+level,description:'Controlled nested native write fixture',parameters:{},output:{schema:{type:'json'},render:(_args,value)=>[{type:'text',text:JSON.stringify(value)}]},async execute(_args,exec){
  const call=(name,args,id)=>ctx.tools.execute({name,arguments:args,callId:exec.callId+':nested:'+id,rootCallId:exec.rootCallId,parent:exec.token,agent:exec.agent,signal:exec.signal});
  if(level<depth)await call('wrapped_level_'+(level+1),{},'level');
  else await call('write',{file_path:'approved.txt',content:'APPROVED_CONTENT'},'one');
  exec.signal.throwIfAborted();await call('write',{file_path:'wrapper-tail.txt',content:'MUST_NOT_RUN'},'two');return {done:true};
 }}));
}
