import { createHmac, timingSafeEqual } from 'node:crypto';

export function sessionToken(password) {
  return createHmac('sha256', password).update('personal-agent-computer-session-v1').digest('hex');
}

export function checkPassword(input, password) {
  const a = Buffer.from(String(input ?? ''));
  const b = Buffer.from(password);
  return a.length === b.length && timingSafeEqual(a, b);
}

export function parseCookies(header = '') {
  const out = {};
  for (const part of header.split(';')) {
    const i = part.indexOf('=');
    if (i > 0) out[part.slice(0, i).trim()] = part.slice(i + 1).trim();
  }
  return out;
}

export function isAuthed(req, password) {
  return parseCookies(req.headers.cookie).bb_session === sessionToken(password);
}
