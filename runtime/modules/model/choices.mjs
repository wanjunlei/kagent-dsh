// One native conversation follows choice index 0, matching kagent ADK.
// Counts and usage retain the upstream totals for all generated candidates.
function choose(value){
 if(!Array.isArray(value.choices))throw new Error('Malformed multi-choice response');
 const indices=new Set();for(const choice of value.choices){if(!Number.isSafeInteger(choice.index)||choice.index<0||indices.has(choice.index))throw new Error('Invalid model choice indices');indices.add(choice.index);}
 return {...value,choices:value.choices.filter(choice=>choice.index===0)};
}
export function selectChoiceJSON(value){const selected=choose(value);if(selected.choices.length!==1)throw new Error('Model did not return choice index 0');return selected;}
export function selectChoiceStream(response){
 if(!response.body||!response.headers.get('content-type')?.includes('text/event-stream'))throw new Error('Multi-choice stream requires SSE');
 let buffer='';const decoder=new TextDecoder();let sawZero=false;
 const line=(raw)=>{
  if(!raw.startsWith('data:'))return raw;
  const data=raw.slice(5).trim();if(data==='[DONE]'){if(!sawZero)throw new Error('Model stream did not return choice index 0');return raw;}
  const value=JSON.parse(data),selected=choose(value);sawZero ||= selected.choices.length===1;return 'data: '+JSON.stringify(selected);
 };
 const body=response.body.pipeThrough(new TransformStream({transform(bytes,controller){
  buffer+=decoder.decode(bytes,{stream:true});let end;
  while((end=buffer.indexOf('\n'))>=0){const raw=buffer.slice(0,end).replace(/\r$/,'');buffer=buffer.slice(end+1);controller.enqueue(new TextEncoder().encode(line(raw)+'\n'));}
  if(buffer.length>1048576)throw new Error('Model SSE line exceeds 1 MiB');
 },flush(controller){buffer+=decoder.decode();if(buffer)controller.enqueue(new TextEncoder().encode(line(buffer)));if(!sawZero)throw new Error('Model stream did not return choice index 0');}}));
 const headers=new Headers(response.headers);headers.delete('content-length');headers.delete('content-encoding');return new Response(body,{status:response.status,statusText:response.statusText,headers});
}
