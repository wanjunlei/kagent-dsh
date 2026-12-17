import test from 'node:test';import assert from 'node:assert/strict';import {generateKeyPairSync,verify} from 'node:crypto';import {createServer} from 'node:https';import {readFileSync,writeFileSync,mkdtempSync,rmSync} from 'node:fs';import {tmpdir} from 'node:os';import {join} from 'node:path';import {execFileSync} from 'node:child_process';import {providerToken} from '../../runtime/modules/model/credentials.mjs';import {modelFetch} from '../../runtime/modules/model/policy.mjs';
test('official GDCH flow signs a real ES256 assertion, exchanges and keeps token scoped/cached only in memory',{skip:!process.env.DSH_EMBEDDING_TEST_EXECUTABLE},async()=>{
 const dir=mkdtempSync(join(tmpdir(),'gdch-test-')),cert=join(dir,'cert.pem'),key=join(dir,'server-key.pem');
 execFileSync('openssl',['req','-x509','-newkey','rsa:2048','-nodes','-days','1','-keyout',key,'-out',cert,'-subj','/CN=127.0.0.1','-addext','subjectAltName=IP:127.0.0.1'],{stdio:'ignore'});
 const pair=generateKeyPairSync('ec',{namedCurve:'P-256'});let exchanges=0,base;
 const server=createServer({key:readFileSync(key),cert:readFileSync(cert)},async(req,res)=>{
  assert.equal(req.url,'/token');assert.equal(req.method,'POST');let raw='';for await(const chunk of req)raw+=chunk;const body=JSON.parse(raw);exchanges++;
  assert.equal(body.audience,'https://model.fixture');assert.equal(body.grant_type,'urn:ietf:params:oauth:token-type:token-exchange');
  const parts=body.subject_token.split('.'),header=JSON.parse(Buffer.from(parts[0],'base64url')),claims=JSON.parse(Buffer.from(parts[1],'base64url'));
  assert.equal(header.alg,'ES256');assert.equal(header.kid,'generated-test-key');assert.equal(claims.iss,'system:serviceaccount:project:agent');assert.equal(claims.aud,base+'/token');
  assert.equal(verify('sha256',Buffer.from(parts[0]+'.'+parts[1]),{key:pair.publicKey,dsaEncoding:'ieee-p1363'},Buffer.from(parts[2],'base64url')),true);
  res.setHeader('content-type','application/json');res.end(JSON.stringify({access_token:'GDCH_ACTUAL_EXCHANGE',token_type:'Bearer',expires_in:3600}));
 });await new Promise(r=>server.listen(0,'127.0.0.1',r));base='https://127.0.0.1:'+server.address().port;
 const path=join(dir,'service-account.json');writeFileSync(path,JSON.stringify({type:'gdch_service_account',format_version:'1',project:'project',name:'agent',ca_cert_path:cert,private_key_id:'generated-test-key',private_key:pair.privateKey.export({type:'pkcs8',format:'pem'}),token_uri:base+'/token'}),{mode:0o600});
 const settings={kind:'gdch',serviceAccountPath:path,audience:'https://model.fixture',executable:process.env.DSH_EMBEDDING_TEST_EXECUTABLE};
 try{
  assert.equal(await providerToken(settings),'GDCH_ACTUAL_EXCHANGE');assert.equal(await providerToken(settings),'GDCH_ACTUAL_EXCHANGE');assert.equal(exchanges,1);
  const seen=[],send=modelFetch(async(request)=>{seen.push(request);return new Response('{}');},{endpoint:'https://model.fixture/v1',credential:settings});
  try{await send('https://model.fixture/v1/chat/completions',{method:'POST',headers:{'content-type':'application/json'},body:'{"model":"m"}'});assert.equal(seen[0].headers.get('authorization'),'Bearer GDCH_ACTUAL_EXCHANGE');assert.equal(seen[0].redirect,'error');await send('https://unrelated.fixture/mcp');assert.equal(seen[1].headers.get('authorization'),null);assert.equal(exchanges,1);}finally{await send.close();}
 }finally{server.closeAllConnections();server.close();rmSync(dir,{recursive:true,force:true});}
});
