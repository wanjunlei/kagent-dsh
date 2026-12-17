import {createInterface} from 'node:readline';
import {appendFileSync} from 'node:fs';
for await(const line of createInterface({input:process.stdin})) {
  const f=JSON.parse(line);if(f.id===undefined)continue;
  let result;
  if(f.method==='initialize')result={protocolVersion:f.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'test-peer',version:'1'}};
  else if(f.method==='tools/list')result={tools:['echo','hidden'].map(name=>({name,description:name,inputSchema:{type:'object',properties:{value:{type:'string'}}}}))};
  else if(f.method==='tools/call'){
    if(process.env.TEST_CALL_LOG)appendFileSync(process.env.TEST_CALL_LOG,f.params.name+'\n');
    result={content:[{type:'text',text:JSON.stringify({value:f.params.arguments?.value,cwd:process.cwd()})}]};
  } else result={};
  process.stdout.write(JSON.stringify({jsonrpc:'2.0',id:f.id,result})+'\n');
}
