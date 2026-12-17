// Private one-shot dispatcher; user decisions are supplied by the Go PendingTurn.
import {readFileSync} from 'node:fs';import {RemoteAgent} from '../modules/agents/remote.mjs';
let input='';for await(const bytes of process.stdin){input+=bytes;if(input.length>1048576)throw new Error('Remote continuation exceeds 1 MiB');}
const request=JSON.parse(input),path=process.argv[2],remote=new RemoteAgent(JSON.parse(readFileSync(path,'utf8')),path);
try{const result=request.cancel?await remote.call({action:'cancel',task_id:request.task_id},request.operation_id,request.parent_context_id):await remote.resume(request.task_id,request.response,request.operation_id,request.parent_context_id);process.stdout.write(JSON.stringify(result));}
catch{process.stderr.write('Remote continuation failed; outcome may be uncertain\n');process.exitCode=1;}
finally{remote.close();}
