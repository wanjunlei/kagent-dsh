import {readFileSync,appendFileSync,watchFile,unwatchFile} from 'node:fs';
import {createInterface} from 'node:readline';
const statePath=process.argv[2],log=process.argv[3];
const send=frame=>process.stdout.write(JSON.stringify({jsonrpc:'2.0',...frame})+'\n');
watchFile(statePath,{interval:20},()=>{
  const state=JSON.parse(readFileSync(statePath));
  for(let i=0;i<(state.burst??1);i++)for(const kind of state.notices??['tools'])send({method:`notifications/${kind}/list_changed`});
});
for await(const line of createInterface({input:process.stdin})){
  const f=JSON.parse(line);if(f.id===undefined)continue;
  const state=JSON.parse(readFileSync(statePath));let result;
  if(f.method==='initialize')result={protocolVersion:f.params.protocolVersion,capabilities:{tools:{listChanged:true},...(state.content?{resources:{listChanged:state.advertise,subscribe:true},prompts:{listChanged:state.advertise}}:{})},serverInfo:{name:'dynamic-peer',version:'1'}};
  else if(f.method==='tools/list'){
    if(state.fail){send({id:f.id,error:{code:-32603,message:'Discovery unavailable'}});continue;}
    result={tools:state.tools};
  }else if(['resources/list','resources/templates/list','prompts/list','resources/read','prompts/get'].includes(f.method)){
    if(state.fail){send({id:f.id,error:{code:-32603,message:'Discovery unavailable'}});continue;}
    const value=state.value??'before';result={ttlMs:600000};
    if(f.method==='resources/list')result.resources=[{uri:'test://'+value,name:value}];
    if(f.method==='resources/templates/list')result.resourceTemplates=[{uriTemplate:'test://'+value+'/{id}',name:value}];
    if(f.method==='prompts/list')result.prompts=[{name:value,description:value}];
    if(f.method==='resources/read')result.contents=[{uri:f.params.uri,text:value}];
    if(f.method==='prompts/get')result.messages=[{role:'user',content:{type:'text',text:value}}];
  }else if(f.method==='tools/call'){
    if(log)appendFileSync(log,f.params.name+'\n');
    result={content:[{type:'text',text:JSON.stringify(f.params)}]};
  }else result={};
  send({id:f.id,result});
}
unwatchFile(statePath);
