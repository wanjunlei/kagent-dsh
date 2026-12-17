import test from 'node:test';import assert from 'node:assert/strict';
import {mkdtempSync,writeFileSync,rmSync} from 'node:fs';import {tmpdir} from 'node:os';import {join} from 'node:path';import {createServer} from 'node:http';
import {DatabaseSync} from 'node:sqlite';import {ActorMemory} from '../../runtime/modules/memory/actor.mjs';
test('Actor memory uses actual embedding helper, persists facts, expires TTL and isolates model/preset scopes',{skip:!process.env.DSH_EMBEDDING_TEST_EXECUTABLE},async()=>{
 const dir=mkdtempSync(join(tmpdir(),'actor-memory-'));let requests=0,fail=false;
 const server=createServer(async(req,res)=>{requests++;assert.equal(req.headers.authorization,'Bearer EMBEDDING_FIXTURE');let b='';for await(const c of req)b+=c;const body=JSON.parse(b);if(fail){res.writeHead(400);res.end('{}');return;}const data=body.input.map((_,index)=>({index,object:'embedding',embedding:Array.from({length:768},(_,i)=>i===0?1:0)}));res.setHeader('content-type','application/json');res.end(JSON.stringify({object:'list',data,model:body.model,usage:{prompt_tokens:3,total_tokens:3}}));});
 await new Promise(r=>server.listen(0,'127.0.0.1',r));const previous=process.env.OPENAI_API_KEY;process.env.OPENAI_API_KEY='EMBEDDING_FIXTURE';
 const settings={ttlDays:15,embedding:{provider:'openai',model:'embed',base_url:'http://127.0.0.1:'+server.address().port+'/v1'},executable:process.env.DSH_EMBEDDING_TEST_EXECUTABLE,statePath:join(dir,'memory.sqlite')},path=join(dir,'spec.json');writeFileSync(path,JSON.stringify(settings));let memory;
 try{
  memory=new ActorMemory(settings,path);const saved=await memory.save('a lasting fact');assert.equal(saved.saved,true);memory.close();
  memory=new ActorMemory(settings,path);assert.equal((await memory.load('fact')).memories[0].id,saved.id);assert.equal((await memory.save('a lasting fact')).id,saved.id);
  const other=new ActorMemory({...settings,statePath:join(dir,'child.sqlite')},path);assert.deepEqual((await other.load('fact')).memories,[]);other.close();
  const changed=new ActorMemory({...settings,embedding:{...settings.embedding,model:'new-model'}},path);assert.deepEqual((await changed.load('fact')).memories,[]);changed.close();
  fail=true;await assert.rejects(()=>memory.save('failed fact'),/provider request failed/);fail=false;
  assert.equal((await memory.load('fact',20)).memories.length,1);
  const db=new DatabaseSync(settings.statePath);db.exec('UPDATE facts SET expires=0');db.close();assert.deepEqual((await memory.load('fact')).memories,[]);assert.ok(requests>=4);
 }finally{memory?.close();if(previous===undefined)delete process.env.OPENAI_API_KEY;else process.env.OPENAI_API_KEY=previous;server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});
