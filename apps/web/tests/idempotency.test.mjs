import {test} from 'node:test';
import assert from 'node:assert/strict';
import {build} from 'esbuild';
import {fileURLToPath} from 'node:url';

// The idempotency key of a request whose outcome is unknown is reused on
// retry; a definitive rejection forgets it, and failures never lock the site.
const compiled=await build({entryPoints:[fileURLToPath(new URL('../src/api.ts',import.meta.url))],bundle:true,write:false,format:'esm',platform:'neutral',mainFields:['module','main']});
const {post,forgetsIdempotencyKey,APIError}=await import('data:text/javascript;base64,'+Buffer.from(compiled.outputFiles[0].text).toString('base64'));

function respond(status){
 return async(_path,init)=>{
  const body=JSON.parse(init.body);
  sent.push(body.requestId);
  if(status===0)throw new TypeError('network down');
  return new Response(JSON.stringify(status<300?{ok:true}:{error:'refused'}),{status,headers:{'Content-Type':'application/json'}});
 };
}
let sent=[];

test('definitive rejections forget the key, uncertain outcomes keep it',async()=>{
 for(const [status,reuse] of [[400,false],[403,false],[422,false],[409,true],[429,true],[503,true],[0,true]]){
  sent=[];
  globalThis.fetch=respond(status);
  const payload={value:'case-'+status};
  await assert.rejects(post('/api/case',{...payload,requestId:'first-'+status}));
  globalThis.fetch=respond(200);
  await post('/api/case',{...payload,requestId:'second-'+status});
  assert.equal(sent[1],reuse?'first-'+status:'second-'+status,`status ${status}`);
 }
 assert.equal(forgetsIdempotencyKey(new APIError('x',400)),true);
 assert.equal(forgetsIdempotencyKey(new APIError('x',409)),false);
 assert.equal(forgetsIdempotencyKey(new TypeError('network')),false);
});

test('many uncertain requests never lock out new ones',async()=>{
 globalThis.fetch=respond(0);
 for(let i=0;i<150;i++)await assert.rejects(post('/api/many',{value:i,requestId:'id-'+i}),/network down/);
 sent=[];
 globalThis.fetch=respond(200);
 await post('/api/many',{value:'fresh',requestId:'fresh-id'});
 assert.deepEqual(sent,['fresh-id']);
});
