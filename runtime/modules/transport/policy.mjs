// Per-route TLS and opt-in caller credentials; never change process-wide TLS.
import {readFileSync,statSync} from 'node:fs';
import {rootCertificates} from 'node:tls';
import {Agent,EnvHttpProxyAgent,getGlobalDispatcher} from 'undici-node24';
const blockedHeaders=new Set(['host','content-length','connection','transfer-encoding','proxy-authorization','proxy-connection','upgrade','keep-alive','te','trailer','mcp-session-id','mcp-protocol-version','last-event-id']);
export function callerHeaders(policy,staticHeaders={}){
  const headers=new Headers();
  if(policy.apiKeyPassthrough||policy.tokenPassthrough||policy.allowedHeaders?.length){
    if(!policy.authPath||statSync(policy.authPath).size>131072)throw new Error('Caller credential context is unavailable');
    const caller=JSON.parse(readFileSync(policy.authPath,'utf8'));
    for(const name of policy.allowedHeaders??[]){
      if(blockedHeaders.has(name.toLowerCase()))throw new Error('Transport-owned caller headers cannot be forwarded');
      const value=caller.headers?.[name.toLowerCase()];if(typeof value==='string')headers.set(name,value);
    }
    for(const [name,value] of Object.entries(staticHeaders))headers.set(name,value);
    if(policy.apiKeyPassthrough||policy.tokenPassthrough){
      if(typeof caller.bearer!=='string'||!caller.bearer||/[\s\r\n]/.test(caller.bearer))throw new Error('A caller bearer credential is required');
      if(policy.authHeader==='api-key'){headers.set('api-key',caller.bearer);headers.delete('authorization');}
      else if(policy.api==='anthropic-messages'){headers.set('x-api-key',caller.bearer);headers.delete('authorization');}
      else headers.set('authorization','Bearer '+caller.bearer);
    }
  }else for(const [name,value] of Object.entries(staticHeaders))headers.set(name,value);
  return headers;
}
export function tlsDispatcher(tls){
  if(!tls||!tls.insecureSkipVerify&&!tls.disableSystemCAs&&!tls.caPath)return undefined;
  const ca=tls.disableSystemCAs?[]:[...rootCertificates];
  for(const path of [process.env.NODE_EXTRA_CA_CERTS,tls.caPath].filter(Boolean)){
    if(statSync(path).size>4*1024*1024)throw new Error('TLS certificate bundle exceeds 4 MiB');
    ca.push(readFileSync(path,'utf8'));
  }
  const settings={rejectUnauthorized:!tls.insecureSkipVerify,ca};
  // Both direct and proxy routes use the configured target TLS policy. Proxy
  // selection and proxy TLS retain the normal environment/egress behavior.
  const globalProxy=/ProxyAgent/.test(getGlobalDispatcher().constructor.name);
  const useProxy=process.env.NODE_USE_ENV_PROXY==='1'||process.execArgv.includes('--use-env-proxy')||process.env.NODE_OPTIONS?.split(/\s+/).includes('--use-env-proxy')||globalProxy;
  if(globalProxy&&!process.env.HTTP_PROXY&&!process.env.HTTPS_PROXY&&!process.env.http_proxy&&!process.env.https_proxy)throw new Error('TLS override needs the custom proxy route in the proxy environment');
  return useProxy?new EnvHttpProxyAgent({connect:settings,requestTls:settings}):new Agent({connect:settings});
}
