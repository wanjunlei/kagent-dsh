import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {once} from 'node:events';
import {mkdtempSync,writeFileSync,rmSync} from 'node:fs';
import {join,resolve} from 'node:path';
import {tmpdir} from 'node:os';
import {setTimeout as delay} from 'node:timers/promises';
import {Client} from '@modelcontextprotocol/client';
import {StdioClientTransport} from '@modelcontextprotocol/client/stdio';

const task=id=>({taskId:id,status:'working',ttl:600000,createdAt:'2026-12-15T00:00:00Z',lastUpdatedAt:'2026-12-15T00:00:00Z'});
export async function fixture(){
  let stream,value='before',reads=0,starts=0,uncertain=false;const tasks=new Map(),calls=[];
  const server=createServer(async(req,res)=>{
    if(req.method==='GET'){res.writeHead(200,{'content-type':'text/event-stream'});stream=res;res.write(': ready\n\n');return;}
    if(req.method==='DELETE'){res.end();return;}
    let raw='';for await(const chunk of req)raw+=chunk;const f=JSON.parse(raw);
    if(f.id===undefined){res.writeHead(202);res.end();return;}
    calls.push(f.method);let result;
    if(f.method==='initialize')result={protocolVersion:f.params.protocolVersion,capabilities:{tools:{listChanged:true},resources:{subscribe:true,listChanged:true},prompts:{listChanged:true},tasks:{requests:{tools:{call:{}}},list:{},cancel:{}}},serverInfo:{name:'feature-fixture',version:'1'}};
    else if(f.method==='tools/list')result={tools:['slow','hidden'].map(name=>({name,inputSchema:{type:'object',properties:{}},execution:{taskSupport:'optional'}}))};
    else if(f.method==='tools/call'){
      assert.ok(f.params.task);assert.equal(f.params.name,'slow');starts++;
      if(uncertain){req.socket.destroy();return;}
      const t=task('task-'+starts);tasks.set(t.taskId,t);result={task:t};
    }else if(f.method==='tasks/get')result=tasks.get(f.params.taskId);
    else if(f.method==='tasks/result')result={content:[{type:'text',text:'TASK_RESULT'}]};
    else if(f.method==='tasks/cancel'){result={...tasks.get(f.params.taskId),status:'cancelled'};tasks.set(f.params.taskId,result);}
    else if(f.method==='resources/read'){reads++;result={ttlMs:600000,contents:[{uri:f.params.uri,text:value}]};}
    else if(f.method==='resources/subscribe'||f.method==='resources/unsubscribe')result={};
    else if(f.method==='prompts/list')result={prompts:[{name:'review',arguments:[{name:'language',required:true}]}]};
    else if(f.method==='prompts/get')result={messages:[{role:'user',content:{type:'text',text:'Review in '+f.params.arguments.language}}]};
    else result={};
    res.setHeader('content-type','application/json');res.end(JSON.stringify({jsonrpc:'2.0',id:f.id,result}));
  });server.listen(0,'127.0.0.1');await once(server,'listening');
  return {url:'http://127.0.0.1:'+server.address().port+'/mcp',get reads(){return reads;},get starts(){return starts;},calls,
    change(next){value=next;stream?.write('data: '+JSON.stringify({jsonrpc:'2.0',method:'notifications/resources/updated',params:{uri:'test://same'}})+'\n\n');},
    notify(method){stream?.write('data: '+JSON.stringify({jsonrpc:'2.0',method})+'\n\n');},
    failStart(){uncertain=true;},close(){stream?.end();server.closeAllConnections();server.close();}};
}
export async function connect(upstream,dir,overrides={},clientOptions={}){
  const path=join(dir,'spec.json');writeFileSync(path,JSON.stringify({type:'http',url:upstream.url,allowedTools:['slow'],extensions:['prompts','resources','tasks'],statePath:join(dir,'tasks.sqlite'),timeoutMs:2000,...overrides}));
  const transport=new StdioClientTransport({command:process.execPath,args:[resolve('runtime/helpers/mcp-bridge.mjs'),path],stderr:'pipe'});
  let diagnostics='';transport.stderr.on('data',b=>diagnostics+=b);
  const client=new Client({name:'features-test',version:'1'},{versionNegotiation:{mode:'legacy'},...clientOptions});
  try{await client.connect(transport,{timeout:5000});return {client,async close(){await client.close();},diagnostics:()=>diagnostics};}
  catch(error){await client.close().catch(()=>{});throw new Error(error.message+': '+diagnostics,{cause:error});}
}
