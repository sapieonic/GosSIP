'use strict';
// CSRF (§9.3): a POST without the token is refused with 403, and so is a form posted from a
// page on another origin, even though the browser sends the session cookie with it.
const http = require('node:http');
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, login } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

test('POST without the CSRF token is refused', async () => {
  const page = await newPage(browser, '192.0.2.21');
  await login(page);
  const res = await page.request.post(env.url + '/dial', {
    form: { to: '+919990000001', from: '+918045671234', trunk_id: 'none', mode: 'echo' },
    maxRedirects: 0,
  });
  assert.equal(res.status(), 403);
  const res2 = await page.request.post(env.url + '/trunks', {
    form: { id: 'csrf-a', host: '127.0.0.2', csrf: 'not-the-token' },
    maxRedirects: 0,
  });
  assert.equal(res2.status(), 403, 'a wrong token is refused too');
  await page.context().close();
});

test('a form posted from another origin is refused', async () => {
  const page = await newPage(browser, '192.0.2.22');
  await login(page);
  // Copy the real token into the foreign page: even with it, the Origin is wrong.
  await page.goto(env.url + '/trunks/new');
  const token = await page.inputValue('[data-testid=trunk-form] input[name=csrf]');

  // A page on another origin (another port of 127.0.0.1: same site, so the browser sends
  // the session cookie; a different origin, so the portal must refuse it).
  const evil = http.createServer((req, res) => {
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
    res.end(`<!doctype html><title>other origin</title>
<form id="f" method="post" action="${env.url}/trunks">
<input name="csrf" value="${token}"><input name="id" value="csrf-evil"><input name="host" value="127.0.0.2">
<input name="port" value="5070"><input name="transport" value="udp"><input name="auth_mode" value="ip">
<input name="number_format" value="e164_plus"><input name="caller_id_header" value="from">
<input name="allowed_prefixes" value="+91"><button type="submit" id="go">go</button></form>`);
  });
  await new Promise((r) => evil.listen(0, '127.0.0.1', r));
  try {
    const foreign = `http://127.0.0.1:${evil.address().port}/`;
    await page.goto(foreign);
    const [resp] = await Promise.all([
      page.waitForResponse((r) => r.url() === env.url + '/trunks' && r.request().method() === 'POST'),
      page.click('#go'),
    ]);
    assert.equal(resp.status(), 403);
  } finally {
    evil.close();
  }
  await page.goto(env.url + '/trunks');
  assert.equal(await page.locator('[data-testid=trunk-csrf-evil]').count(), 0, 'the foreign form created no trunk');
  await page.context().close();
});
