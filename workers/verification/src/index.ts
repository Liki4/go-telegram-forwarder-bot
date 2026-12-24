import { authenticate, receipt, seconds } from './protocol.ts';

interface Env {
  TURNSTILE_SITE_KEY: string;
  TURNSTILE_SECRET_KEY: string;
  VERIFICATION_SECRET: string;
}

const action = 'guest_verify';
const siteverify = 'https://challenges.cloudflare.com/turnstile/v0/siteverify';
const headers = { 'Cache-Control': 'no-store', 'X-Content-Type-Options': 'nosniff' };
const fail = (status: number) => new Response(null, {status, headers});

// Do not depend on Content-Length being present or truthful for streamed bodies.
async function readJSON(source: Request | Response, limit: number) {
  const reader = source.body?.getReader();
  if (!reader) return null;
  const data = new Uint8Array(limit);
  let used = 0;
  for (;;) {
    const {done, value} = await reader.read();
    if (done) break;
    if (value.length > limit - used) {
      void reader.cancel();
      return null;
    }
    data.set(value, used);
    used += value.length;
  }
  const obj = JSON.parse(new TextDecoder().decode(data.subarray(0, used)));
  return obj && typeof obj === 'object' && !Array.isArray(obj) ? obj as Record<string, unknown> : null;
}

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);
    if (url.pathname !== '/api/verify' && url.pathname !== '/api/challenge') return fail(404);
    if (req.method !== 'POST') return fail(405);
    if (req.headers.get('Origin') !== url.origin) return fail(403);
    if (req.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase() !== 'application/json') return fail(415);
    if (!env.TURNSTILE_SITE_KEY || !env.TURNSTILE_SECRET_KEY || !env.VERIFICATION_SECRET) return fail(503);
    const body = await readJSON(req, 4096).catch(() => null);
    if (!body || typeof body.request !== 'string') return fail(400);
    try {
      const challenge = await authenticate(body.request, env.VERIFICATION_SECRET);
      if (!challenge) return fail(403);
      if (challenge.expires <= seconds()) return fail(410);
      if (url.pathname === '/api/challenge') {
        return Response.json({sitekey: env.TURNSTILE_SITE_KEY, action, cdata: challenge.session}, {headers});
      }
      if (typeof body.token !== 'string' || !body.token || body.token.length > 2048) return fail(400);
      const res = await fetch(siteverify, {
        method: 'POST', redirect: 'manual', signal: AbortSignal.timeout(8000),
        body: new URLSearchParams({secret: env.TURNSTILE_SECRET_KEY, response: body.token}),
      });
      if (!res.ok) return fail(503);
      const result = await readJSON(res, 16384);
      if (!result || result.success !== true || result.hostname !== url.hostname ||
          result.action !== action || result.cdata !== challenge.session) return fail(422);
      const signed = await receipt(challenge, env.VERIFICATION_SECRET);
      return signed ? Response.json({receipt: signed}, {headers}) : fail(410);
    } catch {
      // Never echo provider errors, tokens, or Worker secrets to the client.
      return fail(503);
    }
  },
};
