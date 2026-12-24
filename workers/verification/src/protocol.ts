// Counterpart to internal/service/verification/protocol.go. Neither wire
// message contains a Telegram identifier or grants access by itself.
const utf8 = new TextEncoder();
const algorithm = { name: 'HMAC', hash: 'SHA-256' };
const requestPattern = /^q1\.([0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})\.([1-9]\d{9})\.([a-zA-Z0-9_-]{43})$/;

function base64url(bytes: ArrayBuffer): string {
  return btoa(String.fromCharCode(...new Uint8Array(bytes))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

async function key(secret: string, purpose: 'request' | 'receipt'): Promise<CryptoKey> {
  if (!/^[\da-f]{64}$/i.test(secret)) throw Error('Invalid configuration');
  const bytes = Uint8Array.from(secret.match(/../g)!, pair => parseInt(pair, 16));
  const root = await crypto.subtle.importKey('raw', bytes, algorithm, false, ['sign']);
  const derived = await crypto.subtle.sign('HMAC', root, utf8.encode('tg-verify/v1/' + purpose));
  return crypto.subtle.importKey('raw', derived, algorithm, false, ['sign', 'verify']);
}

export type Challenge = { session: string; expires: number };
export const seconds = () => Math.floor(Date.now() / 1000);

export async function authenticate(raw: string, secret: string): Promise<Challenge | null> {
  const match = requestPattern.exec(raw);
  if (!match) return null;
  const [, session, expiry, signature] = match;
  const bytes = Uint8Array.from(atob(signature.replace(/-/g, '+').replace(/_/g, '/') + '='), c => c.charCodeAt(0));
  if (base64url(bytes.buffer) !== signature) return null;
  const valid = await crypto.subtle.verify('HMAC', await key(secret, 'request'), bytes,
    utf8.encode(`q1.${session}.${expiry}`));
  return valid && Number(expiry) <= seconds() + 630 ? { session, expires: Number(expiry) } : null;
}

export async function receipt(challenge: Challenge, secret: string): Promise<string | null> {
  const issued = seconds();
  if (challenge.expires <= issued) return null;
  const body = `r1.${challenge.session}.${issued}.${Math.min(issued + 120, challenge.expires)}`;
  const signature = await crypto.subtle.sign('HMAC', await key(secret, 'receipt'), utf8.encode(body));
  return `${body}.${base64url(signature)}`;
}
