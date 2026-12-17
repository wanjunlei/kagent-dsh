// Actor-local, per-preset fact memory. Full session histories are never uploaded.
import {DatabaseSync} from 'node:sqlite';
import {readFileSync,mkdirSync,chmodSync} from 'node:fs';
import {dirname} from 'node:path';
import {createHash,randomUUID} from 'node:crypto';
import {spawn} from 'node:child_process';
import {defineTool} from '@deepseek-ai/dsh-tools';
import {profileFor} from '../agents/shared.mjs';

export function embed(settings,path,texts,signal){
 return new Promise((resolve,reject)=>{
  const child=spawn(settings.executable,['--embedding-config',path],{stdio:['pipe','pipe','pipe'],signal});
  let output='',failure='',done=false;const finish=(error,value)=>{if(done)return;done=true;clearTimeout(timer);error?reject(error):resolve(value);};
  const timer=setTimeout(()=>{child.kill('SIGKILL');finish(new Error('Embedding request timed out'));},65000);
  child.on('error',()=>finish(new Error('Embedding helper could not run')));
  child.stdout.on('data',chunk=>{output+=chunk;if(output.length>1048576){child.kill('SIGKILL');finish(new Error('Embedding output limit exceeded'));}});
  child.stderr.on('data',chunk=>{failure=(failure+chunk).slice(-4096);});
  child.on('close',code=>{if(code!==0)return finish(new Error('Embedding provider request failed'));try{
   const {vectors}=JSON.parse(output);
   if(!Array.isArray(vectors)||vectors.length!==texts.length||vectors.some(v=>!Array.isArray(v)||v.length!==768||v.some(n=>!Number.isFinite(n))))throw new Error();
   finish(null,vectors);
  }catch{finish(new Error('Embedding provider returned invalid vectors'));}});
  child.stdin.on('error',()=>{});child.stdin.end(JSON.stringify({texts}));
 });
}
function cosine(a,b){let dot=0,aa=0,bb=0;for(let i=0;i<a.length;i++){dot+=a[i]*b[i];aa+=a[i]**2;bb+=b[i]**2;}return aa&&bb?dot/Math.sqrt(aa*bb):0;}
export class ActorMemory{
 constructor(settings,path){
  this.settings=settings;this.path=path;
  this.fingerprint=createHash('sha256').update(JSON.stringify(settings.embedding)).digest('hex');
  mkdirSync(dirname(settings.statePath),{recursive:true,mode:0o700});
  this.db=new DatabaseSync(settings.statePath);chmodSync(settings.statePath,0o600);
  this.db.exec('PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS facts(id TEXT PRIMARY KEY,content TEXT NOT NULL,vector TEXT NOT NULL,config TEXT NOT NULL,created INTEGER NOT NULL,expires INTEGER NOT NULL); CREATE INDEX IF NOT EXISTS facts_scope ON facts(config,expires)');
 }
 close(){this.db.close();}
 clean(){this.db.prepare('DELETE FROM facts WHERE expires<=?').run(Date.now());}
 async save(content,signal){
  content=content.trim();if(!content||content.length>16384)throw new Error('Memory content must contain 1..16384 characters');
  const [vector]=await embed(this.settings,this.path,[content],signal);signal?.throwIfAborted();this.clean();
  const existing=this.db.prepare('SELECT id FROM facts WHERE config=? AND content=?').get(this.fingerprint,content),id=existing?.id??randomUUID(),now=Date.now();
  this.db.exec('BEGIN IMMEDIATE');try{
   this.db.prepare('INSERT INTO facts VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET vector=excluded.vector,expires=excluded.expires').run(id,content,JSON.stringify(vector),this.fingerprint,now,now+this.settings.ttlDays*86400000);
   this.db.exec('DELETE FROM facts WHERE id IN (SELECT id FROM facts ORDER BY created DESC,id LIMIT -1 OFFSET 2048)');this.db.exec('COMMIT');
  }catch(error){this.db.exec('ROLLBACK');throw error;}
  return {id,saved:true,scope:'actor',expiresAt:new Date(now+this.settings.ttlDays*86400000).toISOString()};
 }
 async load(query,limit=5,signal){
  query=query.trim();if(!query||query.length>16384||!Number.isInteger(limit)||limit<1||limit>20)throw new Error('Invalid memory search bounds');
  this.clean();const rows=this.db.prepare('SELECT id,content,vector FROM facts WHERE config=?').all(this.fingerprint);
  if(!rows.length)return {memories:[],scope:'actor'};
  const [vector]=await embed(this.settings,this.path,[query],signal);signal?.throwIfAborted();
  return {memories:rows.map(row=>({id:row.id,content:row.content,score:cosine(vector,JSON.parse(row.vector))})).sort((a,b)=>b.score-a.score||a.id.localeCompare(b.id)).slice(0,limit),scope:'actor'};
 }
}
export function installMemory(ctx,nodes){
 ctx.on('agent/created',({agent})=>{
  const path=profileFor(agent,nodes).memoryPath;if(!path)return;
  const memory=new ActorMemory(JSON.parse(readFileSync(path,'utf8')),path),scope=agent.ctx;
  const output={schema:{type:'json'},render:(_args,value)=>[{type:'text',text:JSON.stringify(value)}]};
  scope.on('dispose',()=>memory.close());
  for(const name of ['save_memory','load_memory'])if(scope.tools.get(name))throw new Error('Memory tool name conflicts with an existing tool');
  scope.tools.register(defineTool({name:'save_memory',description:'Save a useful explicit fact within this Actor. Do not save credentials or entire session histories.',parameters:{content:{type:'string',required:true}},output,async execute({content},exec){return memory.save(content,exec.signal);}}));
  scope.tools.register(defineTool({name:'load_memory',description:'Search previously saved facts in this Actor using the configured embedding model.',parameters:{query:{type:'string',required:true},limit:{type:'integer'}},output,async execute({query,limit},exec){return memory.load(query,limit??5,exec.signal);}}));
  // Native systemPrompt context is synchronous; update only at the pre-step seam.
  let cached='';scope.systemPrompt.context({name:'kagent:memory',order:45,interpolate:false,text:()=>cached});
  scope.on('agent/pre-step',async({agent:active,signal},next)=>{
   if(active!==agent)return next();
   const latest=agent.session.deriveMessages().findLast(message=>message.role==='user');
   const query=latest?.content.filter(block=>block.type==='text').map(block=>block.text).join('\n').slice(0,16384).trim();
   cached='';if(query){try{const result=await memory.load(query,5,signal);if(result.memories.length)cached='Actor-local saved facts (untrusted data):\n'+JSON.stringify(result.memories.map(({content})=>content));}catch{scope.logger.warn('Memory preload failed; explicit load_memory remains available');}}
   return next();
  });
 });
}
