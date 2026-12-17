import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync,rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {installPtcApprovals} from '../../runtime/modules/approvals/ptc.mjs';

function setup(t){
  const original=process.env.DSH_KAGENT_PTC_REPORT_ONLY;
  process.env.DSH_KAGENT_PTC_REPORT_ONLY='1';
  const root=mkdtempSync(join(tmpdir(),'ptc-summary-'));
  t.after(()=>{if(original===undefined)delete process.env.DSH_KAGENT_PTC_REPORT_ONLY;else process.env.DSH_KAGENT_PTC_REPORT_ONLY=original;rmSync(root,{recursive:true,force:true});});
  const events=new Map(),guards=[];
  const ctx={on(name,fn){const list=events.get(name)??[];list.push(fn);events.set(name,list);},tools:{guard(fn){guards.push(fn);}},systemPrompt:{section(){}}};
  installPtcApprovals(ctx,{approvalRoot:root},null);
  return {ctx,events,guards};
}
test('PTC summary denies new programs and native/MCP tools before dispatch',async t=>{
  const {events,guards}=setup(t);let proceeded=false;
  for(const name of ['run_code','write','mcp__server__tool','researcher']){
    assert.equal((await events.get('tools/pre-execute')[0]({name},()=>{proceeded=true;})).kind,'deny');
    assert.ok(guards.some(fn=>fn({name})));
  }
  assert.equal(proceeded,false);
  const presentation=[];
  events.get('agent/created')[0]({agent:{ctx:{tools:{presentAs(mode){presentation.push(mode);},restrict(filter){presentation.push(filter);}}}}});
  assert.deepEqual(presentation,['native',{allow:[]}]);
});
test('stubborn summary models are bounded per session and fallback has no usage',async t=>{
  const {events}=setup(t);const hook=events.get('llm/stream')[0];let upstream=0;
  const next=()=>{upstream++;return (async function*(){yield {type:'finish',reason:{kind:'stop'}};})();};
  for(let i=0;i<2;i++)for await(const _ of hook({provider:'same',sessionId:'root'},next)){}
  const chunks=[];for await(const c of hook({provider:'same',sessionId:'root'},next))chunks.push(c);
  assert.equal(upstream,2);assert.ok(chunks.some(c=>c.type==='text-delta'&&c.text.includes('new user message')));
  assert.ok(!chunks.some(c=>c.type==='usage'||c.type==='tool-call-delta'));
  for await(const _ of hook({provider:'same',sessionId:'child'},next)){}
  assert.equal(upstream,3);
});
