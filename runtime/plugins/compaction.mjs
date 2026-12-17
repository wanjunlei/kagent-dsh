// Map explicit contextConfig to DSH's native durable compaction transaction.
import {readFileSync,existsSync,readdirSync} from 'node:fs';
import {join,dirname} from 'node:path';
import z from '@deepseek-ai/schemastery';
import {z as wire} from 'zod';
import {BasicCompactionEngine} from '@deepseek-ai/dsh-compaction-basic';
import {toolPairingBalancedBefore,toolPairingBalancedAfter} from '@deepseek-ai/dsh-compaction';
import {BlockAssembler} from '@deepseek-ai/dsh-llm';

export const clockDefinition={
 key:'kagentCompactionClock',stateVersion:1,
 stateSchema:wire.object({inherited:wire.number().int(),completed:wire.number().int(),compacted:wire.number().int(),ends:wire.array(wire.object({completed:wire.number().int(),seq:wire.number().int()}))}),
 init:(_header,inherited)=>({inherited,completed:0,compacted:0,ends:[]}),
 apply(state,event){
  if(event.seq<state.inherited)return state;
  if(event.type==='turn/end'&&event.data.reason.kind==='completed'){
   const completed=state.completed+1;return {...state,completed,ends:[...state.ends,{completed,seq:event.seq}].slice(-1024)};
  }
  if(event.type==='user/message'&&event.data.source.kind==='compact-checkpoint')return {...state,compacted:state.completed};
  return state;
 }
};
function waiting(directory){
 const externalPath=join(directory,'external/pending.json');if(existsSync(externalPath)&&!['complete','canceled'].includes(JSON.parse(readFileSync(externalPath,'utf8')).phase))return true;
 if(process.env.DSH_KAGENT_PTC_REPORT_ONLY==='1')return true;
 const replyPath=process.env.DSH_KAGENT_QUESTION_REPLY_FILE;
 if(replyPath){const reply=JSON.parse(readFileSync(replyPath,'utf8'));if(!existsSync(reply.ack_path))return true;}
 const activePath=join(directory,'approval/active.json');
 if(!existsSync(activePath))return false;
 const active=JSON.parse(readFileSync(activePath,'utf8'));
 if(existsSync(join(directory,'questions',active.segment,'question.json')))return true;
 const folder=join(directory,'approval',active.segment);
 return existsSync(folder)&&readdirSync(folder).some(name=>name.endsWith('.json'));
}
export default class KagentCompaction extends BasicCompactionEngine {
 static inject=[...BasicCompactionEngine.inject,'sessionProjections'];
 static Config=z.object({nodesPath:z.string().required()});
 constructor(ctx,config){
  super(ctx);this.nodes=JSON.parse(readFileSync(config.nodesPath,'utf8'));this.directory=dirname(config.nodesPath);
  ctx.sessionProjections.register(clockDefinition);
 }
 settings(agent){return this.nodes[agent.session.header.agentPreset??'kagent-root']?.context;}
 async compactIfNeeded(agent,trigger,signal){
  if(waiting(this.directory))return null;
  const config=this.settings(agent);
  if(!config||trigger==='context-overflow')return super.compactIfNeeded(agent,trigger,signal);
  const meter=this.ctx.tokenMeter.measure(agent.session),clock=this.ctx.sessionProjections.stateOf(agent.session,'kagentCompactionClock');
  const nodes=meter.nodes;let end=-1;
  if(config.interval&&clock.completed-clock.compacted>=config.interval){
   const bound=clock.ends.find(item=>item.completed===clock.completed-config.overlap)?.seq;
   if(bound!==undefined)end=nodes.findLastIndex(node=>node.seq<=bound);
  }
  if(config.tokenThreshold&&meter.totalTokens>=config.tokenThreshold)end=Math.max(end,nodes.length-config.retain-1);
  while(end>=0&&!toolPairingBalancedAfter(agent.session,nodes[end].seq))end--;
  let start=agent.session.deriveMessages()[0]?.role==='system'?1:0;while(start<=end&&!toolPairingBalancedBefore(agent.session,nodes[start].seq))start++;
  if(end<start)return null;
  return this.compactRegion(nodes[start].seq,nodes[end].seq,agent,signal);
 }
 async summarize(input,agent,signal){
  const config=this.settings(agent);if(!config)return super.summarize(input,agent,signal);
  const target=config.summaryProvider?{provider:config.summaryProvider,model:config.summaryModel}:agent.session.requestHeader()?.config??agent.options;
  const instruction=config.prompt||'Summarize prior work accurately. Preserve exact tool names, file paths, decisions, user constraints, pending work and unresolved questions. Do not execute tools or continue the task.';
  const options={provider:target.provider,model:target.model,messages:[...input.messages,{role:'user',content:[{type:'text',text:instruction}]}],
   ...(input.tools?{tools:[...input.tools]}:{}),toolHistory:agent.session.toolHistory(),maxTokens:config.maxTokens,sessionId:agent.session.id,purpose:'compaction',signal:signal?AbortSignal.any([signal,AbortSignal.timeout(config.timeoutMs??60000)]):AbortSignal.timeout(config.timeoutMs??60000)};
  const assembler=new BlockAssembler();for await(const chunk of this.ctx.llm.stream(options))assembler.push(chunk);
  if(['error','aborted','max-tokens'].includes(assembler.finish.kind))throw new Error('Context summary did not complete');
  const rawOutput=assembler.blocks();if(rawOutput.some(block=>block.type==='image'||block.type==='tool-call'))throw new Error('Context summary returned non-summary output');
  const summary=rawOutput.filter(block=>block.type==='text');if(!summary.some(block=>block.text.trim()))throw new Error('Context summary is empty');
  return {summary,rawOutput,llmStreamCall:true,provider:options.provider,model:options.model,maxTokens:config.maxTokens,...(assembler.usage?{usage:assembler.usage}:{})};
 }
}
