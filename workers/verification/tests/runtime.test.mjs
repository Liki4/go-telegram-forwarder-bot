// Exercise the bundled code in workerd, whose fetch implementation differs
// from Node's (notably for redirect handling). All egress is intercepted.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createHmac, randomBytes, randomUUID } from 'node:crypto';
import { Miniflare, Response, convertV4MiniflareOptions } from 'miniflare';

test('workerd validates Siteverify responses and never follows a redirect', async () => {
  const secret = randomBytes(32), session = randomUUID();
  const mac = (key, text) => createHmac('sha256', key).update(text).digest();
  const sign = (purpose, body) => mac(mac(secret, `tg-verify/v1/${purpose}`), body).toString('base64url');
  const expiry = Math.floor(Date.now()/1000) + 600;
  const data = `q1.${session}.${expiry}`;
  const request = `${data}.${sign('request', data)}`;
  const origin = 'https://verify.example.org';
  const calls = [];
  const mf = new Miniflare(convertV4MiniflareOptions({
    cf: false, modules: true, scriptPath: 'dist/index.js', compatibilityDate: '2026-08-01',
    bindings: { VERIFICATION_SECRET: secret.toString('hex'), TURNSTILE_SITE_KEY: 'test', TURNSTILE_SECRET_KEY: 'secret' },
    outboundService: async req => {
      calls.push(req.url);
      const form = new URLSearchParams(await req.text());
      if (form.get('response') === 'redirect') return Response.redirect('https://other.example.org',307);
      return Response.json({ success: form.get('secret') === 'secret', hostname: 'verify.example.org', action: 'guest_verify', cdata: session });
    },
  }));
  const verify = token => mf.dispatchFetch(origin+'/api/verify', {
    method:'POST', headers:{origin, 'Content-Type':'application/json'},body: JSON.stringify({request, token}),
  });
  try {
    const response = await verify('pass');
    assert.equal(response.status, 200);
    const {receipt} = await response.json();
    const fields = receipt.split('.');
    const signature = fields.pop();
    assert.deepEqual(fields.slice(0,2), ['r1',session]);
    assert.equal(signature, sign('receipt', fields.join('.')));
    assert.equal((await verify('redirect')).status,503);
    assert.deepEqual(calls,Array(2).fill('https://challenges.cloudflare.com/turnstile/v0/siteverify'));
  } finally { await mf.dispose(); }
});
