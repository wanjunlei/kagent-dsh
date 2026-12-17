import {readFileSync,openSync,writeSync,fsyncSync,closeSync,renameSync,mkdirSync} from 'node:fs';
import {join} from 'node:path';
import {randomUUID} from 'node:crypto';

export function writeJSON(path,value){
  const temporary=path+'.tmp-'+randomUUID();
  const fd=openSync(temporary,'wx',0o600);
  try{writeSync(fd,JSON.stringify(value));fsyncSync(fd);}finally{closeSync(fd);}
  renameSync(temporary,path);
}

// A protected call is never forwarded from the native DSH process. Its owner
// checkpoints the exact request, cancels this blocked call, and closes DSH.
// Only the separately invoked approved-call path can send the operation.
export async function waitForApproval(spec,params,signal){
  if(!spec.approvalRoot)throw new Error('Approval store is unavailable');
  const active=JSON.parse(readFileSync(join(spec.approvalRoot,'active.json'),'utf8'));
  if(!/^[a-f0-9-]{36}$/.test(active.segment))throw new Error('Invalid approval segment');
  const directory=join(spec.approvalRoot,active.segment);mkdirSync(directory,{recursive:true,mode:0o700});
  writeJSON(join(directory,randomUUID()+'.json'),{version:1,segment:active.segment,server:spec.name,tool:params.name,arguments:params.arguments??{}});
  await new Promise((_,reject)=>{
    if(signal.aborted){reject(signal.reason);return;}
    signal.addEventListener('abort',()=>reject(signal.reason),{once:true});
  });
}
