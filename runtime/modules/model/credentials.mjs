// Provider tokens stay in one ACP process's memory and expire with that process.
import {spawn} from 'node:child_process';
const cache=new WeakMap();
export async function providerToken(settings,signal){
 const entry=cache.get(settings);if(entry&&entry.expiresAt>Date.now()+60000)return entry.accessToken;
 const token=await new Promise((resolve,reject)=>{
  const child=spawn(settings.executable,['--credential'],{stdio:['pipe','pipe','pipe'],signal});let output='',done=false;
  const finish=(error,value)=>{if(done)return;done=true;clearTimeout(timer);error?reject(error):resolve(value);};
  const timer=setTimeout(()=>{child.kill('SIGKILL');finish(new Error('Provider credential acquisition timed out'));},65000);
  child.stdin.on('error',()=>{});child.stderr.on('data',()=>{});child.on('error',()=>finish(new Error('Provider credential helper could not run')));
  child.stdout.on('data',data=>{output+=data;if(output.length>131072){child.kill('SIGKILL');finish(new Error('Provider credential response is invalid'));}});
  child.on('close',code=>{if(code!==0)return finish(new Error('Provider credential acquisition failed'));try{const value=JSON.parse(output),expiresAt=Date.parse(value.expiresAt);if(typeof value.accessToken!=='string'||!value.accessToken||/[\s\r\n]/.test(value.accessToken)||!Number.isFinite(expiresAt)||expiresAt<=Date.now())throw new Error();finish(null,{accessToken:value.accessToken,expiresAt});}catch{finish(new Error('Provider credential response is invalid'));}});
  child.stdin.end(JSON.stringify(settings));
 });cache.set(settings,token);return token.accessToken;
}
