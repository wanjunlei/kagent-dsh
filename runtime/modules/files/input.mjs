// ACP advertises no embedded binary files. Use the native public attachment
// API and a genuine user file message, never a fabricated text interpretation.
import {readFileSync,statSync} from 'node:fs';import {createHash} from 'node:crypto';import {createUserMessage} from '@deepseek-ai/dsh-llm';import {writeJSON} from '../approvals/gate.mjs';
export function installFileInput(ctx){
 const path=process.env.DSH_KAGENT_FILE_INPUT;if(!path)return;
 let admitted=false,committed=false,messageID,owner,files;
 ctx.on('agent/pre-step',async({agent,signal},next)=>{
  if(admitted||agent.session.header.origin==='subagent')return next();
  if(statSync(path).size>16*1048576)throw new Error('File admission exceeds 16 MiB');const manifest=JSON.parse(readFileSync(path,'utf8'));
  if(manifest.version!==1||manifest.native_id!==agent.session.id||!Array.isArray(manifest.files)||manifest.files.length<1||manifest.files.length>24)throw new Error('File admission ownership is invalid');
  const store=ctx.get('attachments');if(!store)throw new Error('Native attachment storage is unavailable');const content=[];files=[];let total=0;
  for(const file of manifest.files){signal.throwIfAborted();const data=Buffer.from(file.data,'base64');total+=data.length;
   if(data.toString('base64')!==file.data||!data.length||total>8*1048576||createHash('sha256').update(data).digest('hex')!==file.digest)throw new Error('File admission bytes are invalid');
   const ref=await store.saveFile({data,name:file.name});if(ref.attachmentId!=='sha256:'+file.digest)throw new Error('Native file digest mismatch');
   content.push({type:'text',text:'User file '+JSON.stringify({name:file.name,media_type:file.media_type,bytes:ref.bytes})+'; use its read-only native file handle and configured tools as needed.'},{type:'file',attachment:ref});
   files.push({digest:file.digest,attachment_id:ref.attachmentId});
  }
  const message=createUserMessage({source:{kind:'user'},content});owner=agent.session.id;messageID=message.id;admitted=true;agent.steer(message);return next();
 });
 ctx.on('session/event',(session,event)=>{if(event.type==='user/message'&&session.id===owner&&event.data.id===messageID){committed=true;writeJSON(path+'.ack',{version:1,native_id:owner,files});}});
 ctx.on('llm/stream',(options,next)=>admitted&&!committed&&options.sessionId===owner?(async function*(){yield {type:'finish',reason:{kind:'stop'}};})():next());
}
