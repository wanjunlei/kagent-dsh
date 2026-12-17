// Compile declared kagent children to the pinned DSH activation manager.
import * as Delegation from '@deepseek-ai/dsh-tool-subagent';
import * as SkillFilesystem from '@deepseek-ai/dsh-skill-filesystem';

export function profileFor(agent, nodes) {
  const preset=agent?.session?.header?.agentPreset;
  if (preset && !Object.hasOwn(nodes,preset)) throw new Error('Unknown persisted kagent child preset');
  return nodes[preset ?? 'kagent-root'];
}

export function installSubAgents(ctx,nodes) {
  ctx.on('agent/created', async ({agent}) => {
    const profile=profileFor(agent,nodes);
    if(profile.skillsDirectory) {
      await agent.ctx.plugin(SkillFilesystem,{
        providerName:'kagent-configured',includeDefaultRoots:false,
        customSkillDirs:[profile.skillsDirectory],watch:false,
      });
    }
    for (const child of profile.children) {
      if(agent.ctx.tools.get(child.name)) throw new Error('Declared subagent tool name conflicts with an existing tool');
      await agent.ctx.plugin(Delegation, {
        provider:'spawn', toolName:child.name, agentPreset:child.preset,
        agentOptions:{provider:child.provider,model:child.model}, maxDepth:8,
      });
      agent.ctx.systemPrompt.context({
        name:'kagent:delegate:'+child.name,order:50,interpolate:false,
        text:`Delegation tool ${child.name}: ${child.description}`,
      });
    }
  });
}
