// Build-only prefetch. apt still validates its signed-index checksums at install.
import {readFileSync,createWriteStream,renameSync,rmSync} from 'node:fs';
import {join,basename} from 'node:path';
import {createHash} from 'node:crypto';
import {Readable,Transform} from 'node:stream';
import {pipeline} from 'node:stream/promises';
import {execFileSync} from 'node:child_process';
import {Agent,EnvHttpProxyAgent} from 'undici-node24';
const dispatcher=process.env.DSH_BUILD_DOWNLOAD_PROXY==='true'?new EnvHttpProxyAgent():new Agent();
const plan=readFileSync('/tmp/deb-uris','utf8').split('\n').filter(line=>line.charCodeAt(0)===39).map(line=>{
 const [quoted,name,size]=line.split(' '),url=quoted.slice(1,-1);
 const [packageName,encodedVersion,architecture]=name.replace(/\.deb$/,'').split('_');
 if(!['https://mirrors.aliyun.com/','https://deb.debian.org/'].some(origin=>url.startsWith(origin))||basename(name)!==name||!name.endsWith('.deb')||!Number.isSafeInteger(+size)||+size<1||+size>100*1048576||!packageName||!encodedVersion||!architecture)throw new Error('Invalid authenticated apt download plan');
 return {url,name,size:+size,packageName,version:decodeURIComponent(encodedVersion),architecture};
});
if(plan.length<1||plan.length>512)throw new Error('apt archive plan exceeds its build bound');
const descriptions=execFileSync('apt-cache',['show','--no-all-versions',...plan.map(entry=>entry.packageName+'='+entry.version)],{encoding:'utf8',maxBuffer:16*1048576});
const metadata=new Map();
for(const paragraph of descriptions.split(/\n\n+/)){
 const fields=Object.fromEntries(paragraph.split('\n').filter(line=>/^[A-Za-z0-9-]+: /.test(line)).map(line=>{const at=line.indexOf(': ');return [line.slice(0,at),line.slice(at+2)];}));
 if(fields.Package&&fields.Version&&fields.Architecture)metadata.set([fields.Package,fields.Version,fields.Architecture].join('_'),fields);
}
const entries=plan.map(entry=>{
 const fields=metadata.get([entry.packageName,entry.version,entry.architecture].join('_'));
 if(!fields||!/^([a-f0-9]{64})$/.test(fields.SHA256??'')||Number(fields.Size)!==entry.size||!decodeURIComponent(new URL(entry.url).pathname).endsWith('/'+fields.Filename))throw new Error('Archive is missing its signed SHA-256, size or filename');
 return {...entry,algorithm:'sha256',digest:fields.SHA256};
});
if(entries.length<1||entries.length>512||entries.reduce((sum,entry)=>sum+entry.size,0)>512*1048576)throw new Error('apt archive download plan exceeds its build bound');
let cursor=0,completed=0;
async function worker(){for(;;){const entry=entries[cursor++];if(!entry)return;const target=join('/var/cache/apt/archives',entry.name),temporary=target+'.prefetch';
 for(let attempt=0;attempt<3;attempt++){
  try{
   const response=await fetch(entry.url,{dispatcher,redirect:'error',signal:AbortSignal.timeout(180000)});if(!response.ok||!response.body)throw new Error('Debian archive request failed');
   let bytes=0;const hash=createHash(entry.algorithm);
   const meter=new Transform({transform(chunk,encoding,callback){bytes+=chunk.length;if(bytes>entry.size)return callback(new Error('Debian archive exceeds its signed size'));hash.update(chunk);callback(null,chunk);}});
   await pipeline(Readable.fromWeb(response.body),meter,createWriteStream(temporary,{mode:0o644}));
   if(bytes!==entry.size||hash.digest('hex')!==entry.digest)throw new Error('Debian archive checksum does not match its authenticated plan');
   renameSync(temporary,target);completed++;if(completed%16===0||completed===entries.length)process.stdout.write('Prefetched '+completed+'/'+entries.length+' authenticated Debian archives\n');break;
  }catch(error){rmSync(temporary,{force:true});if(attempt===2)throw new Error(entry.name+': '+error.message+'; '+(error.cause?.code??error.cause?.message??''));await new Promise(resolve=>setTimeout(resolve,500*(attempt+1)));}
 }
}}
try{await Promise.all(Array.from({length:6},worker));}catch(error){process.stderr.write(error.message+'\n');process.exit(1);}
await dispatcher.close();
