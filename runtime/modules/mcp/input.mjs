// 2026-07-28 in-band elicitation: persist the server's actual continuation,
// then explicitly retry with its requestState and real human inputResponses.
import {DatabaseSync} from 'node:sqlite';import {mkdirSync,chmodSync} from 'node:fs';import {dirname} from 'node:path';import {createHash,randomUUID} from 'node:crypto';
import {withInputRequired,isInputRequiredResult,fromJsonSchema} from '@modelcontextprotocol/client';import {AjvJsonSchemaValidator} from '@modelcontextprotocol/client/validators/ajv';
import {CallToolResultSchema,GetPromptResultSchema,ReadResourceResultSchema} from '@modelcontextprotocol/core';
import {samplingMessages,sampleConfigured} from './sampling.mjs';
const schemas={'tools/call':CallToolResultSchema,'prompts/get':GetPromptResultSchema,'resources/read':ReadResourceResultSchema};
const canonical=value=>Array.isArray(value)?value.map(canonical):value&&typeof value==='object'?Object.fromEntries(Object.keys(value).sort().map(key=>[key,canonical(value[key])])):value;
const digest=value=>createHash('sha256').update(JSON.stringify(canonical(value))).digest('hex');
const bad=message=>Object.assign(new Error(message),{code:-32602});
const validator=new AjvJsonSchemaValidator();
function choices(schema){
 const items=schema.type==='array'?schema.items:schema;
 if(!items||items.type!=='string')return null;
 if(Array.isArray(items.enum)&&items.enum.every(item=>typeof item==='string'))return items.enum.map(value=>({label:value,value}));
 if(Array.isArray(items.oneOf)&&items.oneOf.every(item=>typeof item.const==='string'))return items.oneOf.map(item=>({label:item.title??item.const,value:item.const}));
 return null;
}
export function inputPlan(result,policy={},prepared={}){
 const requests=Object.entries(result.inputRequests??{});if(requests.length>8||!requests.length&&typeof result.requestState!=='string')throw bad('MCP input requires explicit requests or requestState');
 const questions=[],entries=[];
 const add=(question,options,multiple=false)=>{if(questions.length>=8||question.length>8192)throw bad('MCP input exceeds the native question limits');if(options&&(options.length>32||new Set(options.map(option=>option.label)).size!==options.length||options.some(o=>typeof o.label!=='string'||!o.label||o.label.length>512)))throw bad('MCP input choices are invalid or ambiguous');const index=questions.length;questions.push({id:'mcp-input-'+(index+1),question,...(options?{options:options.map(({label})=>({label}))}:{}),...(multiple?{multi_select:true}:{})});return index;};
 if(!requests.length){entries.push({mode:'wait',index:add('The MCP server returned a continuation state without requesting data. Continue the saved operation? No background polling is performed.',[{label:'Continue'},{label:'Decline'}])});}
 for(const [id,request] of requests){
  if(!id||id.length>2048)throw bad('Invalid MCP input request identity');
  if(Object.hasOwn(prepared.responses??{},id))continue;
  const params=request.params??{};
  if(request.method==='roots/list'){
   if(!policy.extensions?.includes('roots'))throw bad('MCP roots are disabled');
   entries.push({id,mode:'roots',index:add('Share only these configured workspace roots with this MCP server? This shares names/URIs, not file contents.\n'+JSON.stringify(policy.inputRoots??[]),[{label:'Continue'},{label:'Decline'}])});continue;
  }
  if(request.method==='sampling/createMessage'){
   if(!policy.extensions?.includes('sampling'))throw bad('MCP sampling is disabled');
   samplingMessages(params,policy.sampling);
   const draft=Object.hasOwn(prepared.drafts??{},id)?prepared.drafts[id]:undefined;
   const text=draft?'Review this generated response before it is sent to the MCP server. Choose Approve, Decline, or enter replacement text.\n'+draft.content.text:'Allow this MCP request to use the currently configured model? Generation is followed by a separate review before release.\n'+JSON.stringify(params);
   entries.push({id,mode:'sampling',params,draft,index:add(text,[{label:draft?'Approve':'Continue'},{label:'Decline'}])});continue;
  }
  if(request.method!=='elicitation/create')throw bad('Unsupported MCP input method');
  if(typeof params.message!=='string'||!params.message.trim())throw bad('MCP elicitation message is absent');
  if(params.mode==='url'){
   const url=new URL(params.url);if(!['https:','http:'].includes(url.protocol)||url.username||url.password||url.href.length>4096)throw bad('Invalid MCP elicitation URL');
   entries.push({id,mode:'url',index:add(params.message+'\nOpen this URL yourself, then choose Continue or Decline. This does not confirm that the server accepted authentication.\n'+url.href,[{label:'Continue'},{label:'Decline'}])});continue;
  }
  if(params.mode!==undefined&&params.mode!=='form'||params.requestedSchema?.type!=='object')throw bad('Unsupported MCP elicitation mode');
  const schema=params.requestedSchema,fields=[];if(!schema.properties||typeof schema.properties!=='object'||!Object.keys(schema.properties).length)throw bad('MCP form must contain explicit fields');
  // Compile the full upstream schema before presenting it. Content is also
  // validated through this public SDK validator before any resume is sent.
  fromJsonSchema(schema,validator);
  for(const [key,property] of Object.entries(schema.properties)){
   if(!property||!['string','boolean','integer','number','array'].includes(property.type))throw bad('MCP form fields must be primitive values or string-enum arrays');
   let options=choices(property);if(property.type==='array'&&!options)throw bad('MCP array input requires explicit string choices');
   if(property.type==='boolean')options=[{label:'true',value:true},{label:'false',value:false}];
   const required=(schema.required??[]).includes(key),label=property.title??key;
   const index=add(params.message+'\n'+label+(property.description?' — '+property.description:'')+(required?' (required; skipping declines this form)':''),options,property.type==='array');
   fields.push({key,index,schema:property,options,required});
  }
  entries.push({id,mode:'form',schema,fields});
 }
 return {questions,entries};
}
export function inputResponses(result,answers,cancel=false,policy={},prepared={}){
 const plan=inputPlan(result,policy,prepared);if(!cancel&&(!Array.isArray(answers)||answers.length!==plan.questions.length))throw bad('MCP answer count mismatch');
 const responses=Object.assign(Object.create(null),prepared.responses??{});
 for(const entry of plan.entries){
  if(['roots','sampling','wait'].includes(entry.mode)){
   const values=cancel?[]:answers[entry.index];
   if(!Array.isArray(values)||values.length>1||values.some(v=>typeof v!=='string'||!v||v.length>8192))throw bad('Invalid MCP permission answer');
   const answer=values[0];
   if(entry.mode==='roots'){
    if(answer&&!['Continue','Decline'].includes(answer))throw bad('Invalid roots decision');
    responses[entry.id]={roots:answer==='Continue'?(policy.inputRoots??[]):[]};continue;
   }
   if(cancel||!answer||answer==='Decline'){responses[entry.id??'local-wait']={__kagentCancel:true};continue;}
   if(entry.mode==='wait'){if(answer!=='Continue')throw bad('Invalid continuation decision');continue;}
   if(entry.draft){responses[entry.id]=answer==='Approve'?entry.draft:{...entry.draft,content:{type:'text',text:answer}};continue;}
   if(answer!=='Continue')throw bad('Invalid sampling decision');
   responses[entry.id]={__kagentGenerate:entry.params};continue;
  }
  if(cancel){responses[entry.id]={action:'cancel'};continue;}
  if(entry.mode==='url'){const values=answers[entry.index];if(!Array.isArray(values)||values.length>1||values[0]&&!['Continue','Decline'].includes(values[0]))throw bad('Invalid MCP URL answer');responses[entry.id]={action:values[0]==='Continue'?'accept':'decline'};continue;}
  const content=Object.create(null);let decline=false,hasValue=false;
  for(const field of entry.fields){const values=answers[field.index];if(!Array.isArray(values)||values.length>33||values.some(v=>typeof v!=='string'||v.length>8192)||field.schema.type!=='array'&&values.length>1)throw bad('Invalid MCP form answer');
   if(!values.length){if(field.required)decline=true;continue;}hasValue=true;let value;
   if(field.options){const actual=values.map(label=>{const option=field.options.find(o=>o.label===label);if(!option)throw bad('MCP answer is not an offered choice');return option.value;});value=field.schema.type==='array'?actual:actual[0];}
   else if(field.schema.type==='integer'||field.schema.type==='number'){if(!/^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$/.test(values[0]))throw bad('MCP numeric answer is invalid');value=Number(values[0]);if(!Number.isFinite(value)||field.schema.type==='integer'&&!Number.isSafeInteger(value))throw bad('MCP number is out of bounds');}
   else value=values[0];content[field.key]=value;
  }
  if(decline||!hasValue){responses[entry.id]={action:'decline'};continue;}
  const validation=fromJsonSchema(entry.schema,validator)['~standard'].validate(content);if(validation.issues)throw bad('MCP form answer does not satisfy the upstream schema');
  responses[entry.id]={action:'accept',content};
 }
 return responses;
}
export class MCPInputs{
 constructor(client,spec){
  this.client=client;this.spec=spec;this.scope=digest({url:spec.url,type:spec.type,command:spec.command,args:spec.args,env:spec.env,headers:spec.headers,allowedTools:spec.allowedTools,tokenPassthrough:spec.tokenPassthrough,protocol:spec.protocol,inputRoots:spec.inputRoots,sampling:spec.sampling,extensions:spec.extensions});
  if(!spec.statePath)throw bad('MCP elicitation requires Actor storage');mkdirSync(dirname(spec.statePath),{recursive:true,mode:0o700});this.db=new DatabaseSync(spec.statePath);chmodSync(spec.statePath,0o600);
  this.db.exec('PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS inputs(scope TEXT,id TEXT,method TEXT,params TEXT,round INTEGER,phase TEXT,pending TEXT,result TEXT,hash TEXT,PRIMARY KEY(scope,id)); CREATE TABLE IF NOT EXISTS input_attempts(scope TEXT,id TEXT,hash TEXT,phase TEXT,result TEXT,PRIMARY KEY(scope,id))');
  this.db.exec('CREATE TABLE IF NOT EXISTS input_drafts(scope TEXT,id TEXT,payload TEXT,PRIMARY KEY(scope,id))');
 }
 close(){this.db.close();}
 owned(id){const row=this.db.prepare('SELECT * FROM inputs WHERE scope=? AND id=?').get(this.scope,id);if(!row)throw bad('MCP continuation is not owned by this Actor and binding');return row;}
 drafts(id){const row=this.db.prepare('SELECT payload FROM input_drafts WHERE scope=? AND id=?').get(this.scope,id);return row?JSON.parse(row.payload):{};}
 marker(id,pending,round){return {kind:'kagent_mcp_input_required',id,round,server:this.spec.name,questions:inputPlan(pending,this.spec,this.drafts(id)).questions};}
 allowed(method,params){if(!schemas[method])throw bad('Unsupported MCP continuation method');if(method==='tools/call'){const list=this.spec.allowedTools;if(list?.length&&!list.includes('*')&&!list.includes(params.name))throw bad('MCP continuation tool is not allowed');}}
 async request(method,params,options){
  if(Object.hasOwn(params,'inputResponses')||Object.hasOwn(params,'requestState'))throw bad('Only the owned human-input continuation may supply inputResponses/requestState');
  this.allowed(method,params);if(this.client.getProtocolEra()!=='modern')throw bad('Durable MCP elicitation requires the negotiated 2026-07-28 protocol');
  const hash=digest({method,params});if(this.db.prepare("SELECT id FROM inputs WHERE scope=? AND hash=? AND phase='sending'").get(this.scope,hash))throw new Error('Identical MCP operation has an uncertain outcome');
  const id=randomUUID();this.db.prepare('INSERT INTO inputs VALUES(?,?,?,?,?,?,?,?,?)').run(this.scope,id,method,JSON.stringify(params),0,'sending',null,null,hash);
  const result=await this.client.request({method,params},withInputRequired(schemas[method]),{...options,allowInputRequired:true});return this.store(id,result,1);
 }
 store(id,result,round){
  this.db.prepare('DELETE FROM input_drafts WHERE scope=? AND id=?').run(this.scope,id);
  if(isInputRequiredResult(result)){
   if(round>32||result.requestState!==undefined&&(typeof result.requestState!=='string'||result.requestState.length>65536)||Buffer.byteLength(JSON.stringify(result))>65536)throw bad('MCP input continuation exceeds bounds');
   const marker=this.marker(id,result,round);this.db.prepare("UPDATE inputs SET round=?,phase='waiting',pending=? WHERE scope=? AND id=?").run(round,JSON.stringify(result),this.scope,id);return marker;
  }
  this.db.prepare("UPDATE inputs SET phase='complete',result=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,id);return result;
 }
 validate(job){const row=this.owned(job.id);if(row.phase!=='waiting'||job.round!==row.round)throw bad('MCP input round is no longer current');return inputResponses(JSON.parse(row.pending),job.answers,job.cancel===true,this.spec,this.drafts(job.id));}
 async resume(job,options){
  const row=this.owned(job.id),hash=digest({id:job.id,round:job.round,answers:job.answers,cancel:job.cancel===true});
  if(typeof job.operation_id!=='string'||!job.operation_id||job.operation_id.length>128)throw bad('MCP input operation_id is required');
  const old=this.db.prepare('SELECT * FROM input_attempts WHERE scope=? AND id=?').get(this.scope,job.operation_id);if(old){if(old.hash!==hash||old.phase!=='complete')throw new Error('MCP input send is uncertain or its answer changed');return JSON.parse(old.result);}
  const responses=this.validate(job),pending=JSON.parse(row.pending);
  if(Object.values(responses).some(r=>r.__kagentCancel)){
   const result={resultType:'complete',isError:true,content:[{type:'text',text:'MCP continuation cancelled locally; no sampling response or retry was sent upstream.'}]};
   this.db.prepare("UPDATE inputs SET phase='complete',result=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,job.id);
   this.db.prepare('INSERT INTO input_attempts VALUES(?,?,?,?,?)').run(this.scope,job.operation_id,hash,'complete',JSON.stringify(result));return result;
  }
  if(Object.values(responses).some(r=>r.__kagentGenerate)){
   this.db.prepare('INSERT INTO input_attempts VALUES(?,?,?,?,?)').run(this.scope,job.operation_id,hash,'sampling',null);
   this.db.prepare("UPDATE inputs SET phase='sampling' WHERE scope=? AND id=?").run(this.scope,job.id);
   const prepared={responses:Object.create(null),drafts:Object.create(null)};this.samplingCalls=[];
   for(const [id,response] of Object.entries(responses)){
    if(response.__kagentGenerate){const sampled=await sampleConfigured(response.__kagentGenerate,{...this.spec.sampling,statePath:this.spec.statePath},options);prepared.drafts[id]=sampled.result;this.samplingCalls.push(sampled.call);}
    else prepared.responses[id]=response;
   }
   if(row.round>=32)throw bad('MCP continuation round limit reached');
   this.db.exec('BEGIN IMMEDIATE');try{
    this.db.prepare('INSERT OR REPLACE INTO input_drafts VALUES(?,?,?)').run(this.scope,job.id,JSON.stringify(prepared));
    this.db.prepare("UPDATE inputs SET phase='waiting',round=round+1 WHERE scope=? AND id=?").run(this.scope,job.id);
    const result=this.marker(job.id,pending,row.round+1);
    this.db.prepare("UPDATE input_attempts SET phase='complete',result=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,job.operation_id);this.db.exec('COMMIT');return result;
   }catch(e){this.db.exec('ROLLBACK');throw e;}
  }
  const params={...JSON.parse(row.params),...(Object.keys(responses).length?{inputResponses:responses}:{}),...(pending.requestState!==undefined?{requestState:pending.requestState}:{})};this.allowed(row.method,params);
  this.db.exec('BEGIN IMMEDIATE');try{
   if(this.db.prepare("SELECT id FROM input_attempts WHERE scope=? AND hash=? AND phase!='complete'").get(this.scope,hash))throw new Error('Identical MCP input send is uncertain');
   this.db.prepare('INSERT INTO input_attempts VALUES(?,?,?,?,?)').run(this.scope,job.operation_id,hash,'sending',null);this.db.prepare("UPDATE inputs SET phase='sending' WHERE scope=? AND id=?").run(this.scope,job.id);this.db.exec('COMMIT');
  }catch(e){this.db.exec('ROLLBACK');throw e;}
  const wire=await this.client.request({method:row.method,params},withInputRequired(schemas[row.method]),{...options,allowInputRequired:true});
  this.db.exec('BEGIN IMMEDIATE');try{const result=this.store(job.id,wire,row.round+1);this.db.prepare("UPDATE input_attempts SET phase='complete',result=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,job.operation_id);this.db.exec('COMMIT');return result;}catch(e){this.db.exec('ROLLBACK');throw e;}
 }
}
