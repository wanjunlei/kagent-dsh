// Convert terminal provider JSON into the pinned native SDK's SSE vocabulary.
// Unknown envelopes/blocks fail before any partially converted content is sent.
function invalid() { throw new Error('Unsupported or malformed non-streaming model response'); }
const object=value=>value!==null && typeof value==='object' && !Array.isArray(value);
const string=value=>typeof value==='string';
const event=(type,fields)=>`event: ${type}\ndata: ${JSON.stringify({type,...fields})}\n\n`;

export async function readModelJSON(response,signal) {
  const reader=response.body?.getReader();if(!reader)invalid();
  const chunks=[];let length=0;
  const abort=()=>{void reader.cancel(signal.reason).catch(()=>{});};
  signal?.addEventListener('abort',abort,{once:true});
  try {
    signal?.throwIfAborted();
    while(true) {
      const {value,done}=await reader.read();signal?.throwIfAborted();if(done)break;
      length+=value.byteLength;
      if(length>16*1024*1024) {await reader.cancel();throw new Error('Non-streaming model response exceeds 16 MiB');}
      chunks.push(value);
    }
    const bytes=new Uint8Array(length);let offset=0;
    for(const chunk of chunks){bytes.set(chunk,offset);offset+=chunk.length;}
    let result;
    try {result=JSON.parse(new TextDecoder('utf-8',{fatal:true}).decode(bytes));}catch{invalid();}
    if(!object(result))invalid();return result;
  } finally {signal?.removeEventListener('abort',abort);reader.releaseLock();}
}

export function nonstreamEvents(value,api='openai-completions') {
  if(!object(value))invalid();
  if(api==='openai-responses')return responsesEvents(value);
  if(api==='anthropic-messages')return anthropicEvents(value);
  if(api!=='openai-completions' || value.error || !Array.isArray(value.choices) || value.choices.length!==1)invalid();
  const chunks=[];
  for(const choice of value.choices) {
    if(!object(choice.message) || !string(choice.finish_reason))invalid();
    const delta={...choice.message};
    if(delta.tool_calls) {
      if(!Array.isArray(delta.tool_calls))invalid();
      delta.tool_calls=delta.tool_calls.map((tool,index)=>({...tool,index}));
    }
    chunks.push({...value,object:'chat.completion.chunk',usage:undefined,choices:[{index:choice.index??0,delta,finish_reason:choice.finish_reason}]});
  }
  if(value.usage)chunks.push({...value,object:'chat.completion.chunk',choices:[],usage:value.usage});
  return chunks.map(c=>'data: '+JSON.stringify(c)+'\n\n').join('')+'data: [DONE]\n\n';
}

function responsesEvents(value) {
  let sequence=0;const emit=(type,fields)=>event(type,{...fields,sequence_number:sequence++});
  if(!string(value.id) || !['completed','incomplete','failed','cancelled'].includes(value.status))invalid();
  if(value.status==='failed' || value.status==='cancelled')return emit('response.failed',{response:value});
  if(value.error || !Array.isArray(value.output))invalid();
  for(const item of value.output) {
    if(!object(item) || !string(item.id))invalid();
    if(item.type==='message') {
      if(item.role!=='assistant' || !Array.isArray(item.content))invalid();
      for(const part of item.content)if(!object(part) || !(part.type==='output_text' && string(part.text) || part.type==='refusal' && string(part.refusal)))invalid();
    } else if(item.type==='function_call') {
      if(!string(item.call_id) || !string(item.name) || !string(item.arguments))invalid();
    } else if(item.type==='reasoning') {
      if(item.summary!==undefined && (!Array.isArray(item.summary) || item.summary.some(part=>!object(part) || part.type!=='summary_text' || !string(part.text))))invalid();
      if(item.content!==undefined && (!Array.isArray(item.content) || item.content.some(part=>!object(part) || part.type!=='reasoning_text' || !string(part.text))))invalid();
    } else invalid();
  }
  let out=emit('response.created',{response:{...value,status:'in_progress',output:[],usage:null,error:null,incomplete_details:null}});
  value.output.forEach((item,output_index)=>{
    const initial={...item,status:'in_progress'};
    if(item.type==='message')initial.content=[];
    if(item.type==='function_call')initial.arguments='';
    if(item.type==='reasoning')initial.summary=[];
    out+=emit('response.output_item.added',{output_index,item:initial});
    if(item.type==='message')item.content.forEach((part,content_index)=>{
      const common={output_index,content_index,item_id:item.id};
      out+=emit('response.content_part.added',{...common,part:part.type==='output_text'?{...part,text:''}:{...part,refusal:''}});
      out+=emit(part.type==='output_text'?'response.output_text.delta':'response.refusal.delta',{...common,delta:part.text??part.refusal});
      out+=emit(part.type==='output_text'?'response.output_text.done':'response.refusal.done',{...common,...(part.type==='output_text'?{text:part.text}:{refusal:part.refusal})});
      out+=emit('response.content_part.done',{...common,part});
    });
    if(item.type==='function_call')out+=emit('response.function_call_arguments.done',{output_index,item_id:item.id,arguments:item.arguments});
    // output_item.done retains encrypted reasoning and original replay metadata.
    out+=emit('response.output_item.done',{output_index,item});
  });
  return out+emit(value.status==='completed'?'response.completed':'response.incomplete',{response:value});
}

function anthropicEvents(value) {
  if(value.type!=='message' || !string(value.id) || value.role!=='assistant' || !string(value.model) || !string(value.stop_reason) || !Array.isArray(value.content))invalid();
  for(const block of value.content) {
    if(!object(block))invalid();
    if(block.type==='text') {if(!string(block.text))invalid();}
    else if(block.type==='tool_use') {if(!string(block.id) || !string(block.name) || !object(block.input))invalid();}
    else if(block.type==='thinking') {if(!string(block.thinking) || !string(block.signature))invalid();}
    else if(block.type==='redacted_thinking') {if(!string(block.data))invalid();}
    else invalid();
  }
  let out=event('message_start',{message:{...value,content:[],stop_reason:null,stop_sequence:null,usage:{...value.usage,output_tokens:0}}});
  value.content.forEach((block,index)=>{
    const initial={...block};
    if(block.type==='text')initial.text='';
    if(block.type==='tool_use')initial.input={};
    if(block.type==='thinking'){initial.thinking='';initial.signature='';}
    out+=event('content_block_start',{index,content_block:initial});
    if(block.type==='text')out+=event('content_block_delta',{index,delta:{type:'text_delta',text:block.text}});
    if(block.type==='tool_use')out+=event('content_block_delta',{index,delta:{type:'input_json_delta',partial_json:JSON.stringify(block.input)}});
    if(block.type==='thinking') {
      out+=event('content_block_delta',{index,delta:{type:'thinking_delta',thinking:block.thinking}});
      out+=event('content_block_delta',{index,delta:{type:'signature_delta',signature:block.signature}});
    }
    out+=event('content_block_stop',{index});
  });
  out+=event('message_delta',{delta:{stop_reason:value.stop_reason,stop_sequence:value.stop_sequence??null},usage:value.usage??{}});
  return out+event('message_stop',{});
}
