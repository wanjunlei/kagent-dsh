import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync,rmSync} from 'node:fs';
import {join} from 'node:path';
import {tmpdir} from 'node:os';
import {setTimeout as delay} from 'node:timers/promises';
import {fixture,connect} from './mcp-feature-fixture.mjs';

const decoded=result=>JSON.parse(result.content[0].text);

test('native-visible prompt tools and resource updates invalidate a held URI cache',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-features-'));const upstream=await fixture();let connection;
  try{
    connection=await connect(upstream,dir);const {client}=connection;
    const names=(await client.listTools()).tools.map(t=>t.name);
    assert.ok(names.includes('kagent_list_prompts')&&names.includes('kagent_get_prompt'));assert.ok(!names.includes('hidden'));
    assert.equal(decoded(await client.callTool({name:'kagent_list_prompts',arguments:{}})).prompts[0].name,'review');
    assert.equal(decoded(await client.callTool({name:'kagent_get_prompt',arguments:{name:'review',arguments:{language:'Chinese'}}})).messages[0].content.text,'Review in Chinese');
    assert.equal(client.getServerCapabilities().resources.subscribe,true);
    assert.equal((await client.readResource({uri:'test://same'})).contents[0].text,'before');
    await client.readResource({uri:'test://same'});assert.equal(upstream.reads,1);
    let notices=0;client.setNotificationHandler('notifications/resources/updated',()=>notices++);
    await client.callTool({name:'kagent_subscribe_resource',arguments:{uri:'test://same'}});
    upstream.change('after');for(let i=0;i<100&&notices===0;i++)await delay(10);assert.equal(notices,1);
    assert.equal((await client.readResource({uri:'test://same'})).contents[0].text,'after');assert.equal(upstream.reads,2);
    await client.callTool({name:'kagent_unsubscribe_resource',arguments:{uri:'test://same'}});upstream.change('ignored');await delay(50);assert.equal(notices,1);
  }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('MCP tasks keep owned IDs and exact operation reservations across bridge restart',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-tasks-'));const upstream=await fixture();let connection;
  try{
    connection=await connect(upstream,dir);const args={name:'slow',arguments:{value:'exact'},operation_id:'operation-1'};
    const result=decoded(await connection.client.callTool({name:'kagent_task_start',arguments:args}));assert.equal(result.task.taskId,'task-1');
    assert.equal(decoded(await connection.client.callTool({name:'kagent_task_start',arguments:args})).task.taskId,'task-1');assert.equal(upstream.starts,1);
    await assert.rejects(connection.client.callTool({name:'kagent_task_start',arguments:{...args,arguments:{changed:true}}}));
    await assert.rejects(connection.client.callTool({name:'kagent_task_start',arguments:{...args,name:'hidden',operation_id:'hidden'}}));assert.equal(upstream.starts,1);
    await connection.close();connection=await connect(upstream,dir);
    assert.equal(decoded(await connection.client.callTool({name:'kagent_task_get',arguments:{taskId:'task-1'}})).status,'working');
    assert.equal(decoded(await connection.client.callTool({name:'kagent_task_list',arguments:{}})).tasks[0].taskId,'task-1');
    await assert.rejects(connection.client.callTool({name:'kagent_task_get',arguments:{taskId:'someone-else'}}));
    const before=upstream.calls.filter(m=>m==='tasks/result').length;
    assert.equal(decoded(await connection.client.callTool({name:'kagent_task_result',arguments:{taskId:'task-1'}})).content[0].text,'TASK_RESULT');
    await connection.client.callTool({name:'kagent_task_result',arguments:{taskId:'task-1'}});
    assert.equal(upstream.calls.filter(m=>m==='tasks/result').length,before+1);
    assert.equal(decoded(await connection.client.callTool({name:'kagent_task_cancel',arguments:{taskId:'task-1'}})).status,'cancelled');
  }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});

test('uncertain task creation never resends after restart or a replacement operation ID',async()=>{
  const dir=mkdtempSync(join(tmpdir(),'dsh-task-uncertain-'));const upstream=await fixture();let connection;
  try{
    connection=await connect(upstream,dir);upstream.failStart();
    const args={name:'slow',arguments:{value:'exact'},operation_id:'original'};
    await assert.rejects(connection.client.callTool({name:'kagent_task_start',arguments:args}));assert.equal(upstream.starts,1);
    await connection.close();connection=await connect(upstream,dir);
    for(const operation_id of ['original','replacement'])await assert.rejects(connection.client.callTool({name:'kagent_task_start',arguments:{...args,operation_id}}));
    assert.equal(upstream.starts,1);
  }finally{await connection?.close();upstream.close();rmSync(dir,{recursive:true,force:true});}
});
