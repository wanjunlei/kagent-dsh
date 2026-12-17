import test from 'node:test';
import assert from 'node:assert/strict';
import {installUserQuestions,validateQuestions} from '../../runtime/modules/input/questions.mjs';

test('native question batches reject ambiguous and oversized identities before waiting',()=>{
  const valid=[{id:'mode',question:'Choose a mode',options:[{label:'PVC',description:'Keep a volume'},{label:'OCI'}]}];
  assert.equal(validateQuestions(valid),valid);
  for(const bad of [[],[{id:'x',question:'One'},{id:'x',question:'Two'}],
    [{id:'x',question:'Choose',options:[{label:'A'},{label:'A'}]}],
    [{id:'x',question:'x'.repeat(8193)}],[{id:'x',question:'Choose',multi_select:'true'}]])assert.throws(()=>validateQuestions(bad));
});

test('only a root-owned bounded timed question reaches native execution',async()=>{
  const events=new Map();let guard;
  const ctx={on(name,fn){events.set(name,fn);},tools:{guard(fn){guard=fn;}},systemPrompt:{section(){}}};
  installUserQuestions(ctx,'/unused',true);
  const root={session:{header:{}},ctx:{plugin:async()=>{}}};await events.get('agent/created')({agent:root});
  const gate=events.get('tools/pre-execute');let calls=0;const next=async()=>{calls++;return {kind:'allow'};};
  const exec={name:'ask_user_question',agent:root,callId:'q',arguments:{questions:[{id:'mode',question:'Choose'}]}};
  for(const timeout of [-1,0,2,120])assert.equal((await gate({...exec,arguments:{...exec.arguments,timeout}},next)).kind,'deny');
  assert.equal((await gate({...exec,agent:{session:{header:{origin:'subagent'}}}},next)).kind,'deny');
  assert.equal((await gate({...exec,parent:{}},next)).kind,'deny');assert.equal(calls,0);
  assert.equal((await gate(exec,next)).kind,'allow');assert.equal(calls,1);
  assert.ok(guard({name:'write',callId:'other'}));
  assert.equal((await gate({...exec,callId:'q2'},next)).kind,'deny');
});

test('reply refusal stops pre-step before a model request can proceed',async()=>{
  const events=new Map();const ctx={on(name,fn){events.set(name,fn);},tools:{guard(){}},systemPrompt:{section(){}},userQuestions:{answer(){return false;}}};
  installUserQuestions(ctx,'/unused',true,{version:1,native_id:'native',call_id:'q',answers:[]});
  const root={session:{id:'native',header:{}},ctx:{plugin:async()=>{}}};await events.get('agent/created')({agent:root});
  let proceeded=false;
  await assert.rejects(events.get('agent/pre-step')({agent:root},async()=>{proceeded=true;}),/no longer pending/);
  assert.equal(proceeded,false);
});
