import test from 'node:test';
import assert from 'node:assert/strict';
import {createServer as httpsServer} from 'node:https';
import {createServer as httpServer} from 'node:http';
import {connect as tcpConnect} from 'node:net';
import {once} from 'node:events';
import {spawnSync} from 'node:child_process';
import {mkdtempSync,readFileSync,writeFileSync,rmSync} from 'node:fs';
import {join} from 'node:path';
import {tmpdir} from 'node:os';
import {modelFetch} from '../../runtime/modules/model/policy.mjs';
import {callerHeaders} from '../../runtime/modules/transport/policy.mjs';
import {connect} from './mcp-feature-fixture.mjs';

function certificate(dir){
 const key=join(dir,'key.pem'),cert=join(dir,'ca.pem');
 const result=spawnSync('openssl',['req','-x509','-newkey','rsa:2048','-nodes','-days','1','-keyout',key,'-out',cert,'-subj','/CN=localhost','-addext','subjectAltName=DNS:localhost,IP:127.0.0.1'],{stdio:'ignore'});
 assert.equal(result.status,0);return {key:readFileSync(key),cert:readFileSync(cert),path:cert};
}
const explain=error=>{error.message+=': '+(error.cause?.code??'')+' '+(error.cause?.message??'');throw error;};
const request=endpoint=>[endpoint+'/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"test"}'}];
async function listening(server){server.listen(0,'127.0.0.1');await once(server,'listening');return server.address().port;}

test('per-route TLS verifies custom CA, rejects untrusted certificates and honors explicit insecure mode',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-tls-')),ca=certificate(dir),server=httpsServer(ca,async(req,res)=>{for await(const _ of req){}res.setHeader('content-type','application/json');res.end('{"ok":true}');});
 const port=await listening(server),endpoint='https://127.0.0.1:'+port+'/v1';const senders=[];
 try{
  const normal=modelFetch(fetch,{endpoint});senders.push(normal);await assert.rejects(normal(...request(endpoint)));
  for(const tls of [{caPath:ca.path,disableSystemCAs:true},{insecureSkipVerify:true}]){
   const send=modelFetch(fetch,{endpoint,tls});senders.push(send);assert.equal((await (await send(...request(endpoint)).catch(explain)).json()).ok,true);
  }
 }finally{await Promise.all(senders.map(s=>s.close()));server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});

test('target TLS overrides preserve HTTPS CONNECT proxy routing',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-tls-proxy-')),ca=certificate(dir),server=httpsServer(ca,async(req,res)=>{for await(const _ of req){}res.end('{}');});
 const target=await listening(server),sockets=new Set();let connects=0;
 const proxy=httpServer();proxy.on('connect',(_req,client,head)=>{
  connects++;const upstream=tcpConnect(target,'127.0.0.1');sockets.add(client);sockets.add(upstream);
  upstream.on('connect',()=>{client.write('HTTP/1.1 200 Connection Established\r\n\r\n');if(head.length)upstream.write(head);client.pipe(upstream);upstream.pipe(client);});
  for(const socket of [client,upstream]){socket.on('error',()=>{});socket.on('close',()=>{sockets.delete(socket);client.destroy();upstream.destroy();});}
 });const port=await listening(proxy),keys=['HTTP_PROXY','HTTPS_PROXY','NO_PROXY','http_proxy','https_proxy','no_proxy','NODE_USE_ENV_PROXY'],previous=Object.fromEntries(keys.map(k=>[k,process.env[k]]));
 for(const key of keys)process.env[key]=key==='NODE_USE_ENV_PROXY'?'1':key.toLowerCase()==='no_proxy'?'':'http://127.0.0.1:'+port;
 const endpoint='https://127.0.0.1:'+target+'/v1',send=modelFetch(fetch,{endpoint,tls:{caPath:ca.path}});
 try{await (await send(...request(endpoint)).catch(explain)).text();assert.equal(connects,1);}
 finally{await send.close();for(const key of keys)if(previous[key]===undefined)delete process.env[key];else process.env[key]=previous[key];for(const socket of sockets)socket.destroy();proxy.close();server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});

test('caller credentials are explicit, transport headers are rejected and static headers retain priority',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-caller-')),authPath=join(dir,'caller.json');
 writeFileSync(authPath,JSON.stringify({bearer:'CALLER_FIXTURE_VALUE',headers:{'x-project':'dynamic','authorization':'Bearer allowed'}}),{mode:0o600});
 try{
  assert.equal(callerHeaders({allowedHeaders:['X-Project'],authPath},{'X-Project':'static'}).get('x-project'),'static');
  assert.equal(callerHeaders({tokenPassthrough:true,authPath},{authorization:'Bearer static'}).get('authorization'),'Bearer CALLER_FIXTURE_VALUE');
  assert.equal(callerHeaders({apiKeyPassthrough:true,api:'anthropic-messages',authPath}).get('x-api-key'),'CALLER_FIXTURE_VALUE');
  assert.throws(()=>callerHeaders({allowedHeaders:['Proxy-Authorization'],authPath}));
  assert.throws(()=>callerHeaders({tokenPassthrough:true,authPath:join(dir,'missing')}));
  const seen=[],endpoint='https://model.example/v1';const send=modelFetch(async(req)=>{seen.push(req);return new Response('{}');},{endpoint,apiKeyPassthrough:true,authPath});
  await send(...request(endpoint)).catch(explain);assert.equal(seen[0].headers.get('authorization'),'Bearer CALLER_FIXTURE_VALUE');assert.equal(seen[0].redirect,'error');
  await send('https://other.example/mcp',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"test"}'});assert.equal(seen[1].headers.get('authorization'),null);await send.close();
 }finally{rmSync(dir,{recursive:true,force:true});}
});

test('MCP TLS and caller bearer apply to the configured upstream connection',async()=>{
 const dir=mkdtempSync(join(tmpdir(),'dsh-mcp-tls-')),ca=certificate(dir),authPath=join(dir,'caller.json');
 writeFileSync(authPath,JSON.stringify({bearer:'MCP_CALLER_FIXTURE',headers:{}}),{mode:0o600});let calls=0;
 const server=httpsServer(ca,async(req,res)=>{
  if(req.method!=='POST'){res.writeHead(405);res.end();return;}
  assert.equal(req.headers.authorization,'Bearer MCP_CALLER_FIXTURE');let raw='';for await(const b of req)raw+=b;const f=JSON.parse(raw);
  if(f.id===undefined){res.writeHead(202);res.end();return;}
  let result;if(f.method==='initialize')result={protocolVersion:f.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'tls-mcp',version:'1'}};
  else if(f.method==='tools/list')result={tools:[{name:'echo',inputSchema:{type:'object',properties:{}}}]};
  else{calls++;result={content:[{type:'text',text:'TLS_MCP_OK'}]};}
  res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,result}));
 });const port=await listening(server);let connection;
 try{connection=await connect({url:'https://127.0.0.1:'+port+'/mcp'},dir,{allowedTools:['echo'],tls:{caPath:ca.path},tokenPassthrough:true,authPath});
  assert.equal((await connection.client.callTool({name:'echo',arguments:{}})).content[0].text,'TLS_MCP_OK');assert.equal(calls,1);
 }finally{await connection?.close();server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});
