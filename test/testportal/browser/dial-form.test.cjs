'use strict';
// The dial form's local validation (§9.3): field errors, and nothing is sent to the edge
// (the audit page shows no call.dial).
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, login, submit } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

// tryDial submits the dial form with the browser's own validation switched off (the
// required attributes would otherwise stop an empty field before the portal sees it).
async function tryDial(page, fields) {
  await page.goto(env.url + '/dial');
  await page.$eval('[data-testid=dial-form]', (f) => { f.noValidate = true; });
  await page.fill('[data-testid=dial-to]', fields.to ?? '');
  await page.fill('[data-testid=dial-from]', fields.from ?? '+918045671234');
  if (fields.ring !== undefined) await page.fill('[name=ring_timeout_s]', fields.ring);
  await submit(page, '[data-testid=dial-submit]');
  assert.equal(new URL(page.url()).pathname, '/dial', `stays on the dial page, at ${page.url()}`);
  const errors = page.locator('[data-testid=dial-errors]');
  assert.ok(await errors.isVisible(), `no field errors for ${JSON.stringify(fields)}`);
  return (await errors.textContent()).replace(/\s+/g, ' ');
}

test('dial form field errors; nothing sent', async () => {
  const page = await newPage(browser, '192.0.2.31');
  await login(page);
  await page.goto(env.url + '/dial');
  await shot(page, 'dial');

  let errs = await tryDial(page, { to: '' });
  assert.match(errs, /\bto\b/i, `empty to: ${errs}`);

  errs = await tryDial(page, { to: '12345' });
  assert.match(errs, /\bto\b/i, `bad E.164: ${errs}`);

  errs = await tryDial(page, { to: '+14155550100' });
  assert.match(errs, /outside the portal's allowed destination prefixes/, `outside prefixes: ${errs}`);

  errs = await tryDial(page, { to: '+919990000001', ring: '100000' });
  assert.match(errs, /ring_timeout_s/, `ring timeout out of range: ${errs}`);

  errs = await tryDial(page, { to: '+919990000001', ring: 'soon' });
  assert.match(errs, /ring_timeout_s: not a whole number/, `ring timeout not a number: ${errs}`);

  // The audit is shared by every spec: look at this client's lines only.
  await page.goto(env.url + '/audit');
  const rows = await page.$$eval('[data-testid=audit] tbody tr', (trs) =>
    trs.map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent.trim())));
  const mine = rows.filter((r) => r[2] === '192.0.2.31');
  assert.ok(mine.some((r) => r[3] === 'login.ok'), `this client's login is audited: ${JSON.stringify(mine)}`);
  assert.ok(!mine.some((r) => r[3] === 'call.dial'), `a call.dial was audited: something was sent to the edge: ${JSON.stringify(mine)}`);
  await page.context().close();
});
