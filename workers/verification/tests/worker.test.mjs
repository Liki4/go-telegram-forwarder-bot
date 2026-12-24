import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import worker from '../src/index.ts';

const v = JSON.parse(readFileSync(new URL('../../../internal/service/verification/testdata/worker.json', import.meta.url)));
const origin = 'https://verify.example.org';
const env = { VERIFICATION_SECRET: v.secret, TURNSTILE_SITE_KEY: 'public-site', TURNSTILE_SECRET_KEY: 'private-key' };
const valid = {success:true, hostname:'verify.example.org', action:'guest_verify', cdata:v.session};
const body = {request:v.request, token:'cf-response'};
function post(path, data, source=origin, bindings=env) {
  return worker.fetch(new Request(origin+path,{method:'POST', headers:{origin:source,'Content-Type':'application/json'},body:JSON.stringify(data)}),bindings);
}

test('Go challenge → exact session → Worker receipt, without disclosing a Telegram credential', async t=>{
  t.mock.method(Date,'now',()=>v.now*1000);
  const siteverify = t.mock.method(globalThis,'fetch',async (url,opts)=>{
    assert.equal(url,'https://challenges.cloudflare.com/turnstile/v0/siteverify');
    assert.deepEqual(Object.fromEntries(opts.body),{secret:env.TURNSTILE_SECRET_KEY,response:body.token});
    return Response.json(valid);
  });
  const challenge=await post('/api/challenge',{request:v.request});
  assert.equal(challenge.status,200);
  assert.deepEqual(await challenge.json(),{sitekey:env.TURNSTILE_SITE_KEY,action:'guest_verify',cdata:v.session});
  assert.equal(siteverify.mock.callCount(),0);
  const res=await post('/api/verify',body);
  assert.equal(res.headers.get('cache-control'),'no-store');
  assert.deepEqual(await res.json(),{receipt:v.receipt});
  Date.now.mock.mockImplementation(()=>1000*(v.now+590));
  assert.deepEqual(await (await post('/api/verify',body)).json(),{receipt:v.late});
});

test('bad signatures, replayed receipts as challenges, incorrect deployment or origin never reach Siteverify',async t=>{
  t.mock.method(Date,'now',()=>v.now*1000);
  const verify=t.mock.method(globalThis,'fetch',async()=>Response.json(valid));
  for (const request of ['',v.receipt,v.request+'=',v.request.replace('955b','855b'),v.request.replace('600.','601.'),v.request+'\n']) {
    assert.equal((await post('/api/verify',{...body,request})).ok,false);
  }
  for(const data of [null,{}, {request:v.request}, {...body,token:'x'.repeat(2049)}, {...body,unknown:'a'.repeat(8192)}]) {
    assert.equal((await post('/api/verify',data)).ok,false);
  }
  assert.equal((await post('/api/verify',body,'https://wrong.example.org')).status,403);
  for(const secret of ['bad', 'af'.repeat(32)]) assert.equal((await post('/api/verify',body,origin,{...env,VERIFICATION_SECRET:secret})).ok,false);
  Date.now.mock.mockImplementation(()=>1000*(v.now+600));
  assert.equal((await post('/api/verify',body)).status,410);
  assert.equal(verify.mock.callCount(),0);
});

test('negative, wrong hostname/action/cdata, non-boolean success or unavailable provider: never sign',async t=>{
  t.mock.method(Date,'now',()=>v.now*1000);
  const provider=t.mock.method(globalThis,'fetch');
  for(const delta of [{success:false},{success:'true'},{hostname:'fake.example.org'},{action:'other'},{cdata:'other'}]) {
    provider.mock.mockImplementation(async()=>Response.json({...valid,...delta}));
    assert.equal((await post('/api/verify',body)).status,422);
  }
  for(const fn of [async()=>Response.json(valid,{status:500}),async()=>new Response('invalid'),async()=>{throw Error('private-key')}]){
    provider.mock.mockImplementation(fn);
    const response=await post('/api/verify',body);
    assert.equal(response.status,503);
    assert.doesNotMatch(await response.text(),/receipt|private-key/);
  }
  provider.mock.mockImplementation(async()=>{Date.now.mock.mockImplementation(()=>1000*(v.now+600));return Response.json(valid)});
  assert.equal((await post('/api/verify',body)).status,410);
});
