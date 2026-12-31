import { test } from 'node:test';
import assert from 'node:assert/strict';
import { DatabaseSync } from 'node:sqlite';
import { readFile, readdir } from 'node:fs/promises';
import worker from './dist/worker.mjs';

const migrations = new URL('migrations/', import.meta.url);
const schema = (await Promise.all((await readdir(migrations)).filter(name => name.endsWith('.sql')).sort()
  .map(name => readFile(new URL(name, migrations), 'utf8')))).join('\n');
const origin = 'https://verify.example.com';
const secret = 'test-management-secret-at-least-32-bytes';
const config = { decision: { url: 'https://lf.bytegoofy.com/verify.js' }, device_id: '1', install_id: '2', portrait: 'p' };

function setup(t) {
  const sqlite = new DatabaseSync(':memory:');
  sqlite.exec(schema);
  t.after(() => sqlite.close());
  const env = { BOT_API_SECRET: secret, DB: {
    prepare(sql) {
      const stmt = sqlite.prepare(sql);
      let values = [];
      return {
        bind(...v) { values = v; return this; },
        async first() { return stmt.get(...values) ?? null; },
        async all() { return { results: stmt.all(...values) }; },
        async run() { return { success: true, meta: stmt.run(...values) }; },
      };
    },
  } };
  const page = (path, init = {}) => worker.fetch(new Request(new URL(path, origin), init), env);
  const bot = (path, method = 'GET', input) => page(path, {
    method, headers: { Authorization: `Bearer ${secret}`, ...(input ? { 'Content-Type': 'application/json' } : {}) },
    ...(input ? { body: JSON.stringify(input) } : {}),
  });
  const create = async () => {
    const response = await bot('/api/soda/sessions', 'POST', { config, expires_in: 600 });
    assert.equal(response.status, 201);
    const { id, url } = await response.json();
    return { id, path: new URL(url).pathname, api: `/api/soda/sessions/${id}` };
  };
  return { sqlite, page, bot, create };
}

test('a page request reaches the bot unchanged and its answer returns to the page', async t => {
  const { sqlite, page, bot, create } = setup(t);
  const { path, api } = await create();
  assert.deepEqual(await (await page(`${path}/state`)).json(), { status: 'pending', config });

  const query = 'aid=386088&next=https%3A%2F%2Fa.b%2F%3Fc%3D1&a_bogus=x%2Fy%3D%3D';
  const answer = page(`${path}/passport/web/validate_code/?${query}`, {
    method: 'POST', body: 'code=31&mix_mode=1',
    headers: { Origin: origin, 'Content-Type': 'application/x-www-form-urlencoded', 'User-Agent': 'Browser/1', 'x-tt-passport-trace-id': 'abc',
      Cookie: 'other=PRIVATE', 'CF-Connecting-IP': '192.0.2.1', 'X-Forwarded-For': '192.0.2.1' },
  });
  let polled;
  do { polled = await (await bot(api)).json(); } while (!polled.requests.length);
  const [{ id, ...request }] = polled.requests;
  assert.deepEqual(request, {
    method: 'POST', path: '/passport/web/validate_code/', query, body: 'code=31&mix_mode=1',
    headers: { 'content-type': 'application/x-www-form-urlencoded', 'user-agent': 'Browser/1', 'x-tt-passport-trace-id': 'abc' },
  });
  const body = '{"message":"success","data":{"ticket":"票据"}}';
  assert.equal((await bot(`${api}/responses`, 'POST', { id, status: 200, body,
    headers: { 'content-type': 'application/json', 'x-ms-token': 'ms', 'set-cookie': 'sessionid=PRIVATE' } })).status, 200);
  const response = await answer;
  assert.equal(response.status, 200);
  assert.equal(response.headers.get('content-type'), 'application/json');
  assert.equal(response.headers.get('x-ms-token'), 'ms');
  assert.equal(response.headers.get('set-cookie'), null);
  assert.equal(await response.text(), body);
  assert.equal(sqlite.prepare('SELECT count(*) AS n FROM soda_requests').get().n, 0);

  assert.equal((await page(`${path}/done`, { method: 'POST', headers: { Origin: origin } })).status, 200);
  assert.deepEqual(await (await bot(api)).json(), { status: 'done', requests: [] });
  assert.deepEqual(await (await page(`${path}/state`)).json(), { status: 'done' });
  assert.equal((await bot(api, 'DELETE')).status, 200);
  assert.equal((await page(`${path}/state`)).status, 410);
});

test('only the bot reads the mailbox and only the page fills it', async t => {
  const { sqlite, page, bot, create } = setup(t);
  assert.equal((await page('/api/soda/sessions', { method: 'POST' })).status, 401);
  const { id, path, api } = await create();
  assert.equal((await page(api)).status, 401);
  assert.equal(sqlite.prepare('SELECT * FROM soda_sessions').get().token_hash.includes(path.split('/').at(-1)), false);
  assert.equal((await (await page(path)).text()).includes(id), false);
  assert.equal((await page(`${path}/done`, { method: 'POST' })).status, 403);
  assert.equal((await page(`${path}/passport/web/send_code/`, { method: 'POST', headers: { Origin: 'https://evil.example' } })).status, 403);
  assert.equal((await page(`${path}/luna/pc/me`)).status, 404);
  assert.equal((await page(`${path}/passport/../luna/pc/me`)).status, 404);
  assert.equal((await page(`/s/${id}/state`)).status, 410);
  sqlite.prepare('UPDATE soda_sessions SET expires_at = 1').run();
  assert.equal((await page(`${path}/state`)).status, 410);
  assert.deepEqual(await (await bot(api)).json(), { status: 'expired' });
});
