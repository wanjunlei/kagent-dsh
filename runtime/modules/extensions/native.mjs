// Explicit operator-installed DSH Cordis plugins; never install packages at runtime.
import {readFileSync} from 'node:fs';import {createHash} from 'node:crypto';import {pathToFileURL} from 'node:url';import {profileFor} from '../agents/shared.mjs';
export function installNativePlugins(ctx,nodes){ctx.on('agent/created',async({agent})=>{
 for(const plugin of profileFor(agent,nodes).nativePlugins??[]){
  if(createHash('sha256').update(readFileSync(plugin.module)).digest('hex')!==plugin.sha256)throw new Error('Configured native plugin module changed');
  const module=await import(pathToFileURL(plugin.module).href);await agent.ctx.plugin(module.default??module,plugin.config??{});
 }
});}
