import { test } from 'node:test';
import assert from 'node:assert/strict';
import { checkPassword, sessionToken, parseCookies, isAuthed } from '../server/auth.js';

test('checkPassword', () => {
  assert.equal(checkPassword('secret', 'secret'), true);
  assert.equal(checkPassword('wrong', 'secret'), false);
  assert.equal(checkPassword(undefined, 'secret'), false);
});

test('parseCookies and isAuthed', () => {
  assert.deepEqual(parseCookies('a=1; bb_session=xyz'), { a: '1', bb_session: 'xyz' });
  const pw = 'secret';
  assert.equal(isAuthed({ headers: { cookie: `bb_session=${sessionToken(pw)}` } }, pw), true);
  assert.equal(isAuthed({ headers: { cookie: 'bb_session=forged' } }, pw), false);
  assert.equal(isAuthed({ headers: {} }, pw), false);
});
