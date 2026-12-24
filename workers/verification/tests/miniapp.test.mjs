import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';
import { setImmediate } from 'node:timers/promises';

const script = readFileSync(new URL('../public/app.js', import.meta.url), 'utf8');
const v = JSON.parse(readFileSync(new URL('../../../internal/service/verification/testdata/worker.json', import.meta.url)));
async function open(status) {
  const sent = [], posts = [];
  let challenge;
  const widget = { clientWidth: 310, replaceChildren() {} };
  const elements = {widget, status: {}, retry: {}, title: {}, subtitle: {}};
  const document = {
    documentElement: {}, getElementById: id => elements[id], createElement: () => ({}),
    head: { appendChild(el) { el.onload(); } },
  };
  const window = {
    Telegram: { WebApp: {ready() {}, initData:'', sendData: data=>sent.push(data)} },
    turnstile: { render(target, options) { challenge = options; } },
  };
  const fetch = async (path, req) => {
    posts.push([path, JSON.parse(req.body)]);
    if (path === '/api/challenge') return Response.json({sitekey:'test',action:'guest_verify',cdata:v.session});
    return Response.json({receipt:v.receipt},{status});
  };
  runInNewContext(script, {window, document, fetch, URLSearchParams, navigator:{language:'zh-CN'},
    location: {hash:`#request=${v.request}&tgWebAppVersion=9.1`}, AbortSignal: {}, AbortController, // older WebViews lack AbortSignal.timeout
    setTimeout:()=>1, clearTimeout() {}});
  await setImmediate();
  assert.equal(challenge.cData, v.session);
  assert.equal(challenge.action, 'guest_verify');
  await Promise.all([challenge.callback('one'),challenge.callback('two')]);
  assert.deepEqual(posts,[['/api/challenge',{request:v.request}],['/api/verify',{request:v.request,token:'one'}]]);
  return {sent,elements};
}

test('reply keyboard requires no initData; send only the signed receipt once',async()=>{
  assert.deepEqual((await open(200)).sent,[v.receipt]);
});
test('a failed verification never calls sendData, even with a receipt-shaped error body',async()=>{
  const {sent,elements}=await open(503);
  assert.deepEqual(sent,[]);
  assert.equal(elements.retry.hidden,false);
});
