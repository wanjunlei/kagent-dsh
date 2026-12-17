// Public A2A transport in a one-shot helper, identities and intent journal in Actor.
import {readFileSync,mkdirSync,chmodSync} from 'node:fs';import {dirname} from 'node:path';import {createHash,randomUUID} from 'node:crypto';import {spawn} from 'node:child_process';import {DatabaseSync} from 'node:sqlite';
import {defineTool} from '@deepseek-ai/dsh-tools';import {profileFor} from './shared.mjs';
export function remoteRequest(settings,path,request,signal){return new Promise((resolve,reject)=>{
 let settled=false,output='';const child=spawn(settings.executable,['--remote-agent-config',path],{stdio:['pipe','pipe','pipe'],signal});
 const finish=(error,value)=>{if(settled)return;settled=true;clearTimeout(timer);error?reject(error):resolve(value);};
 const timer=setTimeout(()=>{child.kill('SIGKILL');finish(new Error('Remote A2A timed out; outcome may be uncertain'));},settings.timeoutMs+5000);
 child.on('error',()=>finish(new Error('Remote A2A helper could not run')));child.stderr.on('data',()=>{});child.stdin.on('error',()=>{});
 child.stdout.on('data',c=>{output+=c;if(output.length>4*1048576){child.kill('SIGKILL');finish(new Error('Remote A2A result exceeds 4 MiB'));}});
 child.on('close',code=>{if(code!==0)return finish(new Error('Remote A2A failed; outcome may be uncertain'));try{const value=JSON.parse(output);if(typeof value.status!=='string'||typeof value.subagent_session_id!=='string')throw new Error();finish(null,value);}catch{finish(new Error('Invalid A2A helper result'));}});
 child.stdin.end(JSON.stringify(request));
});}
export class RemoteAgent{
 constructor(settings,path){
  this.settings=settings;this.path=path;this.scope=createHash('sha256').update(JSON.stringify({url:settings.url,headers:settings.headers,isolate:settings.isolateSessions,tokenPassthrough:settings.tokenPassthrough===true})).digest('hex');
  mkdirSync(dirname(settings.statePath),{recursive:true,mode:0o700});this.db=new DatabaseSync(settings.statePath);chmodSync(settings.statePath,0o600);
  this.db.exec('PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS contexts(scope TEXT PRIMARY KEY,id TEXT); CREATE TABLE IF NOT EXISTS tasks(scope TEXT,id TEXT,context TEXT,state TEXT,value TEXT,PRIMARY KEY(scope,id)); CREATE TABLE IF NOT EXISTS operations(scope TEXT,id TEXT,hash TEXT,phase TEXT,value TEXT,PRIMARY KEY(scope,id))');
 }
 close(){this.db.close();}
 async call(args,callID,parentContextID,signal){
  const action=args.action??'send';if(!['send','get','cancel'].includes(action))throw new Error('Unknown remote A2A action');
  let task;if(args.task_id){task=this.db.prepare('SELECT * FROM tasks WHERE scope=? AND id=?').get(this.scope,args.task_id);if(!task)throw new Error('Remote task is not owned by this Actor and binding');}
  if(action!=='send'){
   if(!task)throw new Error('Owned remote task ID is required');
   const result=await remoteRequest(this.settings,this.path,{Action:action,TaskID:task.id,ParentContextID:parentContextID},signal);this.record(result,task.id);return result;
  }
  if(typeof args.request!=='string'||!args.request.trim()||args.request.length>65536)throw new Error('Remote request must contain 1..65536 characters');
  if(task?.state==='input-required')throw new Error('Remote task requires a verified user response; do not invent an answer');
  const operation=args.operation_id??String(callID);if(typeof operation!=='string'||!operation||operation.length>128)throw new Error('Invalid remote operation_id');
  const hash=createHash('sha256').update(JSON.stringify({request:args.request,task_id:args.task_id??null})).digest('hex');let contextID;
  this.db.exec('BEGIN IMMEDIATE');try{
   const old=this.db.prepare('SELECT * FROM operations WHERE scope=? AND id=?').get(this.scope,operation);
   if(old){if(old.hash!==hash)throw new Error('Remote operation_id arguments changed');if(old.phase!=='complete')throw new Error('Remote send has an uncertain outcome; do not replay');this.db.exec('COMMIT');return JSON.parse(old.value);}
   if(this.db.prepare("SELECT id FROM operations WHERE scope=? AND hash=? AND phase!='complete'").get(this.scope,hash))throw new Error('Identical remote send has an uncertain outcome');
   contextID=task?.context??(this.settings.isolateSessions?'':this.db.prepare('SELECT id FROM contexts WHERE scope=?').get(this.scope)?.id??'');
   this.db.prepare('INSERT INTO operations(scope,id,hash,phase) VALUES(?,?,?,?)').run(this.scope,operation,hash,'sending');this.db.exec('COMMIT');
  }catch(e){this.db.exec('ROLLBACK');throw e;}
  const result=await remoteRequest(this.settings,this.path,{Action:'send',Request:args.request,ContextID:contextID,TaskID:task?.id??'',MessageID:randomUUID(),ParentContextID:parentContextID},signal);
  this.db.exec('BEGIN IMMEDIATE');try{this.record(result,task?.id);this.db.prepare("UPDATE operations SET phase='complete',value=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,operation);this.db.exec('COMMIT');}catch(e){this.db.exec('ROLLBACK');throw e;}return result;
 }
 async resume(taskID,response,operation,parentContextID,signal){
  const task=this.db.prepare('SELECT * FROM tasks WHERE scope=? AND id=?').get(this.scope,taskID);
  if(!task)throw new Error('Remote task is not owned by this Actor and binding');
  const old=JSON.parse(task.value),hash=createHash('sha256').update(JSON.stringify({taskID,response})).digest('hex');
  const prior=this.db.prepare('SELECT * FROM operations WHERE scope=? AND id=?').get(this.scope,operation);
  if(prior){if(prior.hash!==hash||prior.phase!=='complete')throw new Error('Remote human-input result is uncertain');return JSON.parse(prior.value);}
  const current=await remoteRequest(this.settings,this.path,{Action:'get',TaskID:taskID,ParentContextID:parentContextID},signal);
  if(current.subagent_session_id!==task.context||current.task_id!==taskID)throw new Error('Remote human-input ownership changed');
  if(current.status!=='input-required'||JSON.stringify(current.hitl)!==JSON.stringify(old.hitl)){this.record(current,taskID);return current;}
  const hitl=old.hitl;
  if(!hitl||!['tool_approval_response','ask_user_response'].includes(response?.type))throw new Error('Remote task has no valid human response');
  this.db.exec('BEGIN IMMEDIATE');try{
   if(this.db.prepare("SELECT id FROM operations WHERE scope=? AND hash=? AND phase!='complete'").get(this.scope,hash))throw new Error('Identical remote human-input send is uncertain');
   this.db.prepare('INSERT INTO operations(scope,id,hash,phase) VALUES(?,?,?,?)').run(this.scope,operation,hash,'sending');this.db.exec('COMMIT');
  }catch(e){this.db.exec('ROLLBACK');throw e;}
  const result=await remoteRequest(this.settings,this.path,{Action:'send',Request:'Human input supplied',TaskID:taskID,ContextID:task.context,MessageID:randomUUID(),ParentContextID:parentContextID,HITL:response},signal);
  this.db.exec('BEGIN IMMEDIATE');try{this.record(result,taskID);this.db.prepare("UPDATE operations SET phase='complete',value=? WHERE scope=? AND id=?").run(JSON.stringify(result),this.scope,operation);this.db.exec('COMMIT');}catch(e){this.db.exec('ROLLBACK');throw e;}return result;
 }
 record(result,expectedTask){
  if(typeof result.subagent_session_id!=='string'||!result.subagent_session_id)throw new Error('Remote context identity is absent');
  if(expectedTask&&result.task_id!==expectedTask)throw new Error('Remote task identity changed');
  if(result.task_id)this.db.prepare('INSERT INTO tasks VALUES(?,?,?,?,?) ON CONFLICT(scope,id) DO UPDATE SET state=excluded.state,value=excluded.value').run(this.scope,result.task_id,result.subagent_session_id,result.status,JSON.stringify(result));
  if(!this.settings.isolateSessions)this.db.prepare('INSERT INTO contexts VALUES(?,?) ON CONFLICT(scope) DO UPDATE SET id=excluded.id').run(this.scope,result.subagent_session_id);
 }
}
export function installRemoteAgents(ctx,nodes,external){ctx.on('agent/created',({agent})=>{
 for(const path of profileFor(agent,nodes).remotePaths??[]){const settings=JSON.parse(readFileSync(path,'utf8'));if(agent.ctx.tools.get(settings.name))throw new Error('Remote agent tool conflicts with an existing tool');
  const remote=new RemoteAgent(settings,path);agent.ctx.on('dispose',()=>remote.close());
  agent.ctx.tools.register(defineTool({name:settings.name,description:settings.description||'Call a configured remote agent using A2A. Nonterminal task states are actual remote states; query by its returned task_id.',parameters:{request:{type:'string'},action:{type:'string',enum:['send','get','cancel']},task_id:{type:'string'},operation_id:{type:'string'}},output:{schema:{type:'json'},render:(_args,value)=>[{type:'text',text:JSON.stringify(value)}]},async execute(args,exec){const result=await remote.call(args,exec.callId,process.env.DSH_KAGENT_PUBLIC_CONTEXT_ID||exec.agent.session.id,exec.signal);return external.remote(exec,result);}}));
 }
});}
