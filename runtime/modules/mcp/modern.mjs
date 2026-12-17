// Downstream 2026 subscription streams are adapted to the existing scoped
// upstream connection. Only supported notification filters are acknowledged.
import {SUBSCRIPTION_ID_META_KEY} from '@modelcontextprotocol/client';
const invalid=()=>Object.assign(new Error('Invalid subscription filter'),{code:-32602});
export class ModernSubscriptions {
  constructor(features,send){this.features=features;this.send=send;this.listeners=new Map();}
  async listen(id,filter,options){
    if(!filter||typeof filter!=='object'||Array.isArray(filter))throw invalid();
    const keys=new Set(['toolsListChanged','resourcesListChanged','promptsListChanged','resourceSubscriptions']);
    if(Object.keys(filter).some(key=>!keys.has(key)))throw invalid();
    const honored={};
    for(const [key,kind] of [['toolsListChanged','tools'],['resourcesListChanged','resources'],['promptsListChanged','prompts']]){
      if(filter[key]!==undefined&&typeof filter[key]!=='boolean')throw invalid();
      if(filter[key]&&this.features.caps[kind]?.listChanged)honored[key]=true;
    }
    if(filter.resourceSubscriptions!==undefined&&(!Array.isArray(filter.resourceSubscriptions)||filter.resourceSubscriptions.length>128||
      new Set(filter.resourceSubscriptions).size!==filter.resourceSubscriptions.length||filter.resourceSubscriptions.some(uri=>typeof uri!=='string'||!uri||uri.length>2048)))throw invalid();
    if(filter.resourceSubscriptions?.length&&this.features.enabled.has('resources')&&this.features.caps.resources?.subscribe)honored.resourceSubscriptions=[...filter.resourceSubscriptions];
    const acquired=[];const owner='listen:'+String(id);
    try{
      for(const uri of honored.resourceSubscriptions??[]){await this.features.subscribe(uri,options,owner);acquired.push(uri);}
      if(options.signal.aborted)return;
      this.listeners.set(id,honored);
      this.send({method:'notifications/subscriptions/acknowledged',params:{_meta:{[SUBSCRIPTION_ID_META_KEY]:id},notifications:honored}});
      await new Promise(resolve=>options.signal.addEventListener('abort',resolve,{once:true}));
    }finally{
      this.listeners.delete(id);
      for(const uri of acquired)await this.features.unsubscribe(uri,options,owner).catch(()=>{});
    }
  }
  publish(frame){
    const key={'notifications/tools/list_changed':'toolsListChanged','notifications/resources/list_changed':'resourcesListChanged','notifications/prompts/list_changed':'promptsListChanged'}[frame.method];
    for(const [id,filter] of this.listeners){
      const selected=key?filter[key]:frame.method==='notifications/resources/updated'&&filter.resourceSubscriptions?.includes(frame.params?.uri);
      if(selected)this.send({...frame,params:{...frame.params,_meta:{...frame.params?._meta,[SUBSCRIPTION_ID_META_KEY]:id}}});
    }
  }
}
