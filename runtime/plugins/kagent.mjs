// A fixed DSH plugin keeps the compiler-provided instruction literal.
import { readFileSync, existsSync } from 'node:fs';
import { dirname, join } from 'node:path';
import {installPtcApprovals} from '../modules/approvals/ptc.mjs';
import { installNativeApprovals } from '../modules/approvals/native.mjs';
import { installModelPolicy } from '../modules/model/policy.mjs';
import { installChildApprovals } from '../modules/approvals/child.mjs';
import { installSubAgents, profileFor } from '../modules/agents/shared.mjs';
import {installUserQuestions} from '../modules/input/questions.mjs';
import {installMemory} from '../modules/memory/actor.mjs';
import {installRemoteAgents} from '../modules/agents/remote.mjs';
import {installNativePlugins} from '../modules/extensions/native.mjs';
import {installExternalInputs} from '../modules/input/external.mjs';
import {installFileInput} from '../modules/files/input.mjs';
import {installFileTools} from '../modules/files/tools.mjs';
import {installClaudeHooks} from '../modules/extensions/claude-hooks.mjs';
export const name = 'kagent-instructions';
export const inject = ['systemPrompt','tools','fs','workingDirectory','userQuestions','subprocess','llm','agents'];
export function apply(ctx) {
  installFileInput(ctx);
  const path=join(dirname(process.env.DSH_KAGENT_INSTRUCTIONS_FILE),'subagents.json');
  const nodes=existsSync(path) ? JSON.parse(readFileSync(path,'utf8')) : null;
  installFileTools(ctx,nodes);
  const nativePath=join(dirname(path),'native-approval.json');
  const replayPath=process.env.DSH_KAGENT_NATIVE_REPLAY_FILE;
  const replay=replayPath ? JSON.parse(readFileSync(replayPath,'utf8')) : null;
  const questionsRoot=join(dirname(path),'questions');
  const questionPolicy=JSON.parse(readFileSync(join(questionsRoot,'config.json'),'utf8'));
  const questionReply=process.env.DSH_KAGENT_QUESTION_REPLY_FILE;
  let programs;
  if(!replay)installUserQuestions(ctx,questionsRoot,questionPolicy.enabled,questionReply?JSON.parse(readFileSync(questionReply,'utf8')):null,nodes,()=>programs);
  const nativePolicy=JSON.parse(readFileSync(nativePath,'utf8'));
  if(nodes)installClaudeHooks(ctx,nodes,nativePolicy);
  programs=installPtcApprovals(ctx,nativePolicy,replay);
  installNativeApprovals(ctx,nativePolicy,replay,nodes,programs);
  if (!replay && process.env.DSH_KAGENT_MODEL_POLICY) installModelPolicy(ctx, JSON.parse(readFileSync(process.env.DSH_KAGENT_MODEL_POLICY, 'utf8')));
  if(nodes) {
    installNativePlugins(ctx,nodes);
    installMemory(ctx,nodes);
    installRemoteAgents(ctx,nodes,installExternalInputs(ctx,nodes,dirname(path),programs));
    installSubAgents(ctx,nodes);
    const continuation=process.env.DSH_KAGENT_CHILD_CONTINUATION_FILE;
    installChildApprovals(ctx,nodes,join(dirname(path),'approval'),continuation ? JSON.parse(readFileSync(continuation,'utf8')) : null,programs);
  }
  ctx.systemPrompt.section({
    name: 'kagent:instruction', order: 20,
    text: nodes ? ({agent})=>profileFor(agent,nodes).instruction : readFileSync(process.env.DSH_KAGENT_INSTRUCTIONS_FILE, 'utf8'),
    interpolate: false,
  });
}
