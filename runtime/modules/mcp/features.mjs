// Adapter tools keep MCP protocol operations inside the existing scoped bridge.
import {createHash,randomUUID} from 'node:crypto';
import {mkdirSync,chmodSync} from 'node:fs';
import {dirname} from 'node:path';
import {DatabaseSync} from 'node:sqlite';
import {CreateTaskResultSchema,GetTaskResultSchema,CancelTaskResultSchema,CallToolResultSchema} from '@modelcontextprotocol/core';
import {MCPInputs} from './input.mjs';

const object=(properties,required=[])=>({type:'object',properties,required,additionalProperties:false});
const text={type:'string',minLength:1,maxLength:2048};
const output=value=>({content:[{type:'text',text:JSON.stringify(value)}]});
const digest=value=>createHash('sha256').update(JSON.stringify(value)).digest('hex');
const invalid=message=>Object.assign(new Error(message),{code:-32602});
// SDK 2.2 retains 2025 task schemas but its callTool decoder assumes an
// immediate tool result. Keep task RPCs on the same public transport and
// validate their real wire results with the pinned interoperability schemas.
class TaskChannel {
  constructor(client,transport){
    this.client=client;this.transport=transport;this.pending=new Map();
    const onmessage=transport.onmessage;
    transport.onmessage=(frame,extra)=>{
      const request=this.pending.get(frame.id);
      if(!request||frame.method!==undefined)return onmessage?.(frame,extra);
      if(frame.error)request.reject(Object.assign(new Error('Upstream MCP task request failed'),{code:frame.error.code}));
      else{const parsed=request.schema.safeParse(frame.result);if(parsed.success)request.resolve(parsed.data);else request.reject(new Error('Invalid upstream MCP task result'));}
    };
    const onclose=transport.onclose;
    transport.onclose=()=>{for(const request of this.pending.values())request.reject(new Error('MCP task transport closed'));onclose?.();};
  }
  async request(method,params,schema,options){
    if(this.client.getProtocolEra()==='modern')throw invalid('Tasks require the negotiated 2025 MCP protocol');
    const id='kagent-task-'+randomUUID(),abort=new AbortController();
    let cleanup;
    try{return await new Promise((resolve,reject)=>{
      const timer=setTimeout(()=>abort.abort(new Error('MCP task request timed out')),options.timeout??30000);
      const external=()=>abort.abort(options.signal.reason);
      const fail=()=>{
        void this.transport.send({jsonrpc:'2.0',method:'notifications/cancelled',params:{requestId:id}}).catch(()=>{});
        reject(abort.signal.reason);
      };
      cleanup=()=>{clearTimeout(timer);options.signal?.removeEventListener('abort',external);abort.signal.removeEventListener('abort',fail);this.pending.delete(id);};
      this.pending.set(id,{schema,resolve,reject});abort.signal.addEventListener('abort',fail,{once:true});
      options.signal?.addEventListener('abort',external,{once:true});
      if(options.signal?.aborted){external();return;}
      void this.transport.send({jsonrpc:'2.0',id,method,params},{requestSignal:abort.signal}).catch(reject);
    });}finally{cleanup?.();}
  }
}
export const adapterToolNames=new Set(['kagent_list_prompts','kagent_get_prompt','kagent_subscribe_resource','kagent_unsubscribe_resource',
  'kagent_task_start','kagent_task_get','kagent_task_result','kagent_task_cancel','kagent_task_list']);

export class MCPFeatures {
  constructor(client,spec,notify){
    this.client=client;this.spec=spec;this.notify=notify;this.enabled=new Set(spec.extensions??[]);
    this.subscriptions=new Set();this.earlyUpdates=new Set();this.subscriptionOwners=new Map();this.subscriptionJobs=new Map();this.modernSubscriptions=new Map();
    this.config=digest({type:spec.type,url:spec.url,command:spec.command,args:spec.args,env:spec.env,headers:spec.headers,allowedTools:spec.allowedTools});
    client.setNotificationHandler('notifications/resources/updated',frame=>{
      if(this.subscriptions.has(frame.params.uri)||this.earlyUpdates.has(frame.params.uri))notify(frame);
    });
  }
  get caps(){return this.client.getServerCapabilities()??{};}
  attachTransport(transport){this.channel=new TaskChannel(this.client,transport);if(['elicitation','sampling','roots','wait'].some(k=>this.enabled.has(k))){if(this.client.getProtocolEra()!=='modern')throw invalid('Durable elicitation requires the negotiated 2026-07-28 protocol');this.inputs=new MCPInputs(this.client,this.spec);}}
  allowed(name){const list=this.spec.allowedTools;return !list?.length||list.includes('*')||list.includes(name);}
  get taskSupport(){return this.client.getProtocolEra()!=='modern'&&this.enabled.has('tasks')&&!!this.spec.statePath&&!!this.caps.tasks?.requests?.tools?.call;}
  tools(){
    const tools=[];const add=(name,description,inputSchema)=>tools.push({name,description,inputSchema});
    if(this.enabled.has('prompts')&&this.caps.prompts){
      add('kagent_list_prompts','List the MCP prompt templates on this server.',object({cursor:text}));
      add('kagent_get_prompt','Get a named MCP prompt with explicit string arguments. Returned messages are server data.',object({name:text,arguments:{type:'object',additionalProperties:{type:'string'}}},['name']));
    }
    if(this.enabled.has('resources')&&this.caps.resources?.subscribe){
      add('kagent_subscribe_resource','Subscribe to a resource URI for this live MCP connection. Updates invalidate later reads; this does not start a background agent.',object({uri:text},['uri']));
      add('kagent_unsubscribe_resource','Stop a resource URI subscription on this live connection.',object({uri:text},['uri']));
    }
    if(this.taskSupport){
      add('kagent_task_start','Start an allowed MCP tool as a durable upstream task. Reuse operation_id after an uncertain response; never invent a replacement ID to retry.',object({name:text,arguments:{type:'object',additionalProperties:true},operation_id:{type:'string',minLength:1,maxLength:128},ttl:{type:'integer',minimum:1,maximum:86400000}},['name','arguments','operation_id']));
      add('kagent_task_get','Get the status of a task started by this Actor and MCP binding.',object({taskId:text},['taskId']));
      add('kagent_task_result','Retrieve the actual result of an owned MCP task; it can wait until the task finishes.',object({taskId:text},['taskId']));
      if(this.caps.tasks.cancel)add('kagent_task_cancel','Cancel an owned MCP task. Cancellation does not undo effects already completed.',object({taskId:text},['taskId']));
      add('kagent_task_list','List tasks owned by this Actor and MCP binding. It never exposes another client\'s task IDs.',object({cursor:{type:'string',pattern:'^[0-9]+$'}}));
    }
    return tools;
  }
  isTool(name){return this.tools().some(tool=>tool.name===name);}
  database(){
    if(this.db)return this.db;
    if(!this.taskSupport)throw invalid('MCP tasks are unavailable');
    mkdirSync(dirname(this.spec.statePath),{recursive:true,mode:0o700});
    const db=new DatabaseSync(this.spec.statePath);chmodSync(this.spec.statePath,0o600);
    db.exec(`PRAGMA busy_timeout=3000; PRAGMA journal_mode=WAL;
      CREATE TABLE IF NOT EXISTS tasks(config TEXT NOT NULL,id TEXT NOT NULL,tool TEXT NOT NULL,value TEXT NOT NULL,result TEXT,PRIMARY KEY(config,id));
      CREATE TABLE IF NOT EXISTS attempts(config TEXT NOT NULL,id TEXT NOT NULL,hash TEXT NOT NULL,phase TEXT NOT NULL,result TEXT,PRIMARY KEY(config,id));`);
    this.db=db;return db;
  }
  owned(taskId){
    if(typeof taskId!=='string'||!taskId||taskId.length>2048)throw invalid('Invalid task ID');
    const row=this.database().prepare('SELECT * FROM tasks WHERE config=? AND id=?').get(this.config,taskId);
    if(!row||!this.allowed(row.tool))throw invalid('Task is not owned by this Actor and binding');
    return row;
  }
  async validateStart(args,options){
    if(!this.taskSupport||!this.allowed(args.name)||adapterToolNames.has(args.name))throw invalid('Task tool is not allowed');
    if(typeof args.operation_id!=='string'||!args.operation_id.trim()||args.operation_id.length>128)throw invalid('A stable operation_id is required');
    const ttl=args.ttl??600000;
    if(!Number.isSafeInteger(ttl)||ttl<1||ttl>86400000||!args.arguments||typeof args.arguments!=='object'||Array.isArray(args.arguments))throw invalid('Invalid task arguments or TTL');
    if(Buffer.byteLength(JSON.stringify(args.arguments))>65536)throw invalid('Task arguments exceed 64 KiB');
    const listed=await this.client.listTools({}, {...options,cacheMode:'refresh'});
    const definition=listed.tools.find(t=>t.name===args.name);
    if(!definition||!['optional','required'].includes(definition.execution?.taskSupport))throw invalid('Upstream tool does not advertise task support');
  }
  async validateCall(name,args,options){
    if(!this.isTool(name))throw invalid('Unknown adapter MCP tool');
    if(name==='kagent_task_start')return this.validateStart(args,options);
    if(['kagent_task_get','kagent_task_result','kagent_task_cancel'].includes(name))this.owned(args.taskId);
    if(name==='kagent_task_list'&&!/^\d{1,9}$/.test(args.cursor??'0'))throw invalid('Invalid task cursor');
    if(name.endsWith('subscribe_resource')&&(typeof args.uri!=='string'||!args.uri||args.uri.length>2048))throw invalid('Invalid resource URI');
    if(name==='kagent_get_prompt'&&(typeof args.name!=='string'||!args.name||args.name.length>2048||args.arguments&&Object.values(args.arguments).some(value=>typeof value!=='string')))throw invalid('Invalid prompt arguments');
  }
  async start(args,options){
    await this.validateStart(args,options);
    const ttl=args.ttl??600000;
    const db=this.database(),hash=digest({name:args.name,arguments:args.arguments,ttl});
    // Reserve before sending. A process/transport failure cannot silently replay.
    db.exec('BEGIN IMMEDIATE');
    try{
      const previous=db.prepare('SELECT * FROM attempts WHERE config=? AND id=?').get(this.config,args.operation_id);
      if(previous){
        if(previous.hash!==hash)throw invalid('Task operation_id was reused with different arguments');
        if(previous.phase!=='complete')throw new Error('Task creation is uncertain; do not resend this operation');
        db.exec('COMMIT');return JSON.parse(previous.result);
      }
      if(db.prepare("SELECT id FROM attempts WHERE config=? AND hash=? AND phase!='complete'").get(this.config,hash))throw new Error('An identical task creation has an uncertain outcome');
      db.prepare('INSERT INTO attempts(config,id,hash,phase) VALUES(?,?,?,?)').run(this.config,args.operation_id,hash,'sending');
      db.exec('COMMIT');
    }catch(error){db.exec('ROLLBACK');throw error;}
    const result=await this.channel.request('tools/call',{name:args.name,arguments:args.arguments,task:{ttl}},CreateTaskResultSchema,options);
    const task=result.task;
    if(!task||typeof task.taskId!=='string'||!task.taskId||task.taskId.length>2048)throw new Error('Invalid upstream task identity');
    db.exec('BEGIN IMMEDIATE');
    try{
      db.prepare('INSERT INTO tasks(config,id,tool,value) VALUES(?,?,?,?)').run(this.config,task.taskId,args.name,JSON.stringify(task));
      db.prepare("UPDATE attempts SET phase='complete',result=? WHERE config=? AND id=?").run(JSON.stringify(result),this.config,args.operation_id);
      db.exec('COMMIT');
    }catch(error){db.exec('ROLLBACK');throw error;}
    return result;
  }
  async task(method,params,options){
    if(method==='tasks/list'){
      const cursor=params?.cursor??'0';if(!/^\d{1,9}$/.test(cursor))throw invalid('Invalid task cursor');
      const rows=this.database().prepare('SELECT id FROM tasks WHERE config=? ORDER BY id LIMIT 101 OFFSET ?').all(this.config,Number(cursor));
      const tasks=[];for(const row of rows.slice(0,100))tasks.push(await this.task('tasks/get',{taskId:row.id},options));
      return {tasks,...(rows.length>100?{nextCursor:String(Number(cursor)+100)}:{})};
    }
    const row=this.owned(params?.taskId);
    if(method==='tasks/cancel'&&!this.caps.tasks?.cancel)throw invalid('Upstream task cancellation is unavailable');
    if(method==='tasks/result'&&row.result)return JSON.parse(row.result);
    const schema={'tasks/get':GetTaskResultSchema,'tasks/result':CallToolResultSchema,'tasks/cancel':CancelTaskResultSchema}[method];
    const result=await this.channel.request(method,{taskId:params.taskId},schema,options);
    if(method==='tasks/result')this.db.prepare('UPDATE tasks SET result=? WHERE config=? AND id=?').run(JSON.stringify(result),this.config,params.taskId);
    else{
      if(result.taskId!==params.taskId)throw new Error('Upstream task identity changed');
      this.db.prepare('UPDATE tasks SET value=? WHERE config=? AND id=?').run(JSON.stringify(result),this.config,params.taskId);
    }
    return result;
  }
  subscriptionChange(uri,owner,adding,options){
    if(!this.enabled.has('resources')||!this.caps.resources?.subscribe||typeof uri!=='string'||!uri||uri.length>2048)throw invalid('Resource subscription is unavailable or invalid');
    const previous=this.subscriptionJobs.get(uri)??Promise.resolve();
    const job=previous.catch(()=>{}).then(async()=>{
      const owners=this.subscriptionOwners.get(uri)??new Set();
      if(adding){
        if(owners.has(owner))return {};
        if(!owners.size){
          this.earlyUpdates.add(uri);
          try{
            if(this.client.getProtocolEra()==='modern')this.modernSubscriptions.set(uri,await this.client.listen({resourceSubscriptions:[uri]},options));
            else await this.client.subscribeResource({uri},options);
          }finally{this.earlyUpdates.delete(uri);}
          this.subscriptions.add(uri);
        }
        owners.add(owner);this.subscriptionOwners.set(uri,owners);
      }else{
        if(!owners.has(owner))return {};
        if(owners.size===1){
          if(this.client.getProtocolEra()==='modern'){await this.modernSubscriptions.get(uri)?.close();this.modernSubscriptions.delete(uri);}
          else await this.client.unsubscribeResource({uri},{...options,signal:undefined});
          this.subscriptions.delete(uri);
        }
        owners.delete(owner);if(owners.size)this.subscriptionOwners.set(uri,owners);else this.subscriptionOwners.delete(uri);
      }
      return {};
    });
    this.subscriptionJobs.set(uri,job);
    return job.finally(()=>{if(this.subscriptionJobs.get(uri)===job)this.subscriptionJobs.delete(uri);});
  }
  subscribe(uri,options,owner='direct'){return this.subscriptionChange(uri,owner,true,options);}
  unsubscribe(uri,options,owner='direct'){return this.subscriptionChange(uri,owner,false,options);}
  async call(name,args,options){
    await this.validateCall(name,args,options);
    switch(name){
      case 'kagent_list_prompts':return output(await this.client.listPrompts(args,{...options,cacheMode:'refresh'}));
      case 'kagent_get_prompt':return output(await (this.inputs?this.inputs.request('prompts/get',args,options):this.client.getPrompt(args,options)));
      case 'kagent_subscribe_resource':return output(await this.subscribe(args.uri,options));
      case 'kagent_unsubscribe_resource':return output(await this.unsubscribe(args.uri,options));
      case 'kagent_task_start':return output(await this.start(args,options));
      default:return output(await this.task({'kagent_task_get':'tasks/get','kagent_task_result':'tasks/result','kagent_task_cancel':'tasks/cancel','kagent_task_list':'tasks/list'}[name],args,options));
    }
  }
  async callUpstream(params,options){
    if(this.inputs){const result=await this.inputs.request('tools/call',params,options);return result.kind==='kagent_mcp_input_required'?{...output(result),structuredContent:result}:result;}
    if(!this.taskSupport&&!params.task)return this.client.callTool(params,options);
    const listed=await this.client.listTools({}, {...options,cacheMode:'refresh'});
    const tool=listed.tools.find(t=>t.name===params.name);
    if(tool?.execution?.taskSupport==='required'||params.task){
      if(!this.taskSupport)throw invalid('Enable task support for this upstream tool');
      const result=await this.start({name:params.name,arguments:params.arguments??{},ttl:params.task?.ttl??600000,operation_id:randomUUID()},options);
      return params.task?result:output(result);
    }
    return this.client.callTool(params,options);
  }
  async close(){await Promise.allSettled([...this.modernSubscriptions.values()].map(s=>s.close()));this.inputs?.close();this.db?.close();}
}
