// Bounded local extraction and explicit user-facing image publication.
import {readFileSync,mkdirSync} from 'node:fs';
import {randomUUID} from 'node:crypto';
import {writeJSON} from '../approvals/gate.mjs';
import {declaredApprovalPath} from '../approvals/child.mjs';
import {join,dirname,extname,basename} from 'node:path';
import {unzipSync} from 'fflate';import {SaxesParser} from 'saxes';
import {defineTool} from '@deepseek-ai/dsh-tools';

const MAX=8*1048576,TEXT=262144;
function xmlParts(xml,mode,shared=[]){
 const parser=new SaxesParser({xmlns:false});let result='',cellType='',value='',inValue=false,insideText=false;
 const append=text=>{result+=text;if(Buffer.byteLength(result)>TEXT)throw new Error('Extracted document text exceeds 256 KiB');};
 parser.on('doctype',()=>{throw new Error('Document XML must not contain a DTD');});
 parser.on('opentag',tag=>{const n=tag.name.split(':').at(-1);if(n==='c'){cellType=tag.attributes.t??'';value='';}if(n==='v')inValue=true;if(n==='t')insideText=true;});
 parser.on('text',text=>{if(mode==='sheet'){if(inValue)value+=text;else if(insideText)append(text);}else if(insideText)append(text);});
 parser.on('closetag',tag=>{const n=tag.name.split(':').at(-1);if(n==='t')insideText=false;if(n==='v')inValue=false;if(mode==='sheet'&&n==='c'){append(cellType==='s'?(shared[Number(value)]??''):value);append('\t');}if(['p','row','si'].includes(n))append('\n');});
 parser.write(xml).close();return result;
}
export function extractOffice(data,extension){
 if(data.length>MAX)throw new Error('Document exceeds 8 MiB');let total=0,count=0;
 const archive=unzipSync(data,{filter(entry){if(++count>2048)throw new Error('Document archive has too many entries');
  const wanted=/^(?:word\/document\.xml|ppt\/slides\/slide\d+\.xml|xl\/(?:sharedStrings\.xml|worksheets\/sheet\d+\.xml))$/.test(entry.name);
  if(wanted){total+=entry.originalSize;if(entry.originalSize>MAX||total>16*1048576)throw new Error('Expanded document exceeds 16 MiB');}return wanted;
 }});
 const keys=Object.keys(archive).sort((a,b)=>a.localeCompare(b,'en',{numeric:true}));
 let shared=[];if(archive['xl/sharedStrings.xml'])shared=xmlParts(Buffer.from(archive['xl/sharedStrings.xml']).toString('utf8'),'text').split('\n');
 const prefix=extension==='.docx'?'word/':extension==='.pptx'?'ppt/':extension==='.xlsx'?'xl/worksheets/':null;
 if(!prefix)throw new Error('Supported Office formats are DOCX, XLSX and PPTX');
 const chunks=keys.filter(key=>key.startsWith(prefix)).map(key=>({part:key,text:xmlParts(Buffer.from(archive[key]).toString('utf8'),extension==='.xlsx'?'sheet':'text',shared)}));
 if(!chunks.length)throw new Error('Office document contains no readable document parts');
 if(Buffer.byteLength(JSON.stringify(chunks))>TEXT)throw new Error('Extracted document text exceeds 256 KiB');
 return {format:extension.slice(1),parts:chunks,scope:'text-extraction',limitations:'No OCR, layout rendering, macros or formula recalculation.'};
}
export async function runConverter(scope,argv,data,cwd,signal,timeout=60000){
 const effective=AbortSignal.any([signal,AbortSignal.timeout(timeout)]);effective.throwIfAborted();
 const runtime=scope.get('subprocess');if(!runtime)throw new Error('Native subprocess runtime is unavailable');
 const executable=await runtime.resolveExecutable(argv[0],undefined,effective);
 const handle=runtime.spawn({argv:[executable,...argv.slice(1)],cwd,graceMs:1000,signal:effective,stdio:{stdin:'pipe',stdout:{maxBytes:TEXT},stderr:{maxBytes:4096}}});
 handle.stdin.on('error',()=>{});handle.stdin.end(data);
 const outcome=await handle.done;effective.throwIfAborted();
 if(outcome.exitCode!==0)throw new Error('Configured local converter failed');
 const output=handle.collected.stdout.readFrom(0);if(output.lossy)throw new Error('Converter output exceeds 256 KiB');return output.text;
}
async function readTarget(scope,args,exec){
 const cwd=await scope.workingDirectory.ensure(exec.agent,exec.signal),target=await scope.fs.resolve(args.file_path,{cwd,signal:exec.signal}),info=await scope.fs.stat(target,exec.signal);
 if(info?.type!=='file'||info.size>MAX)throw new Error('A regular file of at most 8 MiB is required');
 const data=await scope.fs.readBytes(target,exec.signal,MAX);scope.emit('fs/observed',target,{kind:'present',version:info.version},exec);return {data:Buffer.from(data),cwd};
}
export function installFileTools(ctx,nodes){
 const settings=JSON.parse(readFileSync(join(dirname(process.env.DSH_KAGENT_INSTRUCTIONS_FILE),'file-tools.json'),'utf8'));if(!settings)return;
 ctx.on('agent/created',({agent})=>{const scope=agent.ctx,output={schema:{type:'json'},render:(_args,value)=>[{type:'text',text:JSON.stringify(value)}]};
  for(const name of ['extract_document','inspect_media','publish_image'])if(scope.tools.get(name))throw new Error('Configured file tool name conflicts');
  scope.tools.register(defineTool({name:'extract_document',description:'Extract actual document text. PDF/OOXML use local parsers; DOC/XLS/PPT use the installed converter. Set ocr=true for scanned PDF or image text.',parameters:{file_path:{type:'string',required:true},ocr:{type:'boolean'}},output,async execute(args,exec){const {data,cwd}=await readTarget(ctx,args,exec),extension=extname(args.file_path).toLowerCase();
   if(args.ocr===true||['.png','.jpg','.jpeg','.gif','.webp'].includes(extension)){
    const command=settings.documentConverters?.ocr;if(!command)throw new Error('OCR converter is disabled');
    if(!['.pdf','.png','.jpg','.jpeg','.gif','.webp'].includes(extension))throw new Error('OCR requires a PDF or raster image');
    return {format:extension.slice(1),conversion:JSON.parse(await runConverter(ctx,[...command,'--format',extension.slice(1)],data,cwd,exec.signal,settings.timeoutMs)),scope:'configured-ocr'};
   }
   if(['.doc','.xls','.ppt'].includes(extension)){
    const command=settings.documentConverters?.[extension.slice(1)];if(!command)throw new Error('Legacy Office converter is disabled');
    return {format:extension.slice(1),conversion:JSON.parse(await runConverter(ctx,command,data,cwd,exec.signal,settings.timeoutMs)),scope:'legacy-office-text'};
   }
   if(extension==='.pdf'){if(!data.subarray(0,5).equals(Buffer.from('%PDF-')))throw new Error('PDF signature is invalid');return {format:'pdf',text:await runConverter(ctx,['/usr/bin/pdftotext','-layout','-','-'],data,cwd,exec.signal,settings.timeoutMs),scope:'text-extraction',limitations:'No OCR; a scanned PDF may have no text.'};}
   return extractOffice(data,extension);
  }}));
  scope.tools.register(defineTool({name:'inspect_media',description:'Read actual audio/video metadata. If an operator configured a converter for this kind, return its actual transcript/description. Metadata alone does not interpret content.',parameters:{file_path:{type:'string',required:true},kind:{type:'string',enum:['audio','video'],required:true},convert:{type:'boolean'}},output,async execute(args,exec){const {data,cwd}=await readTarget(ctx,args,exec),argv=settings.mediaConverters?.[args.kind];
   if(args.convert===true){if(!argv)throw new Error('No '+args.kind+' content converter is configured');return {kind:args.kind,text:await runConverter(ctx,argv,data,cwd,exec.signal,settings.timeoutMs),scope:'configured-converter'};}
   return {kind:args.kind,metadata:JSON.parse(await runConverter(ctx,['/usr/bin/ffprobe','-v','error','-show_format','-show_streams','-of','json','pipe:0'],data,cwd,exec.signal,settings.timeoutMs)),contentInterpreted:false,converterConfigured:!!argv};
  }}));
  scope.tools.register(defineTool({name:'publish_image',description:'Explicitly return an actual local raster image to the user as a downloadable A2A image artifact. This does not generate images.',parameters:{file_path:{type:'string',required:true}},output:{schema:{type:'json'},render:(_args,value)=>[{type:'text',text:JSON.stringify({published:true,name:value.name,bytes:value.attachment.bytes})},{type:'image',attachment:value.attachment}]},async execute(args,exec){const {data}=await readTarget(ctx,args,exec);if(data.length>4*1048576)throw new Error('Published image exceeds 4 MiB');const attachments=scope.get('attachments');if(!attachments)throw new Error('Native image storage is unavailable');const mediaType=data.subarray(0,8).equals(Buffer.from([137,80,78,71,13,10,26,10]))?'image/png':data[0]===255&&data[1]===216?'image/jpeg':data.subarray(0,3).toString()==='GIF'?'image/gif':data.subarray(0,4).toString()==='RIFF'&&data.subarray(8,12).toString()==='WEBP'?'image/webp':null;if(!mediaType)throw new Error('Only actual PNG/JPEG/GIF/WebP images can be published');const attachment=await attachments.saveImage({data,mediaType,name:basename(args.file_path)});
    {
     const path=agent.session.header.origin==='subagent'?declaredApprovalPath(ctx,agent,nodes):[{id:agent.session.id,preset:agent.session.header.agentPreset??'kagent-root'}],base=dirname(process.env.DSH_KAGENT_INSTRUCTIONS_FILE),active=JSON.parse(readFileSync(join(base,'approval/active.json'),'utf8'));
     if(path[0].id!==active.native_id||!/^[a-f0-9-]{36}$/.test(active.segment))throw new Error('Image publication has no owned Actor segment');
     const directory=join(base,'published',active.segment);mkdirSync(directory,{recursive:true,mode:0o700});
     writeJSON(join(directory,randomUUID()+'.json'),{version:1,segment:active.segment,root_native_id:active.native_id,native_path:path,call_id:exec.callId,content:{type:'image',mimeType:mediaType,data:data.toString('base64')}});
    }
    return {name:basename(args.file_path),attachment};}}));
 });
}
