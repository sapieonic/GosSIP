'use strict';
// The call detail timeline (§9.3): the control request and response, ringing, answer, the
// media socket's start, and hangup, each callback with a valid signature; an event's raw
// JSON opens as JSON.
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, fitsPhone, login, pushTrunk, dial, submit, waitFor, timelineHas, waitFinal } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

test('timeline with valid signatures; raw JSON opens', async () => {
  const page = await newPage(browser, '192.0.2.51');
  await login(page);
  await pushTrunk(page, 'detail');
  const id = await dial(page, { to: '+919990000201', trunk: 'detail', mode: 'echo' });
  await waitFor('answer', async () => {
    await page.reload();
    return timelineHas(page, 'callback', 'answer');
  });
  await submit(page, '[data-testid=hangup]');
  await waitFinal(page);

  assert.ok(await timelineHas(page, 'control', 'POST /v1/calls'), 'control request and response');
  assert.ok(await timelineHas(page, 'ws', 'start'), 'media socket start');
  for (const name of ['ringing', 'answer', 'hangup']) {
    const row = page.locator(`[data-testid=event][data-kind=callback][data-name="${name}"]`).first();
    assert.ok(await row.isVisible(), `${name} callback in the timeline`);
    assert.equal((await row.locator('[data-testid=event-sig]').textContent()).trim(), 'valid', `${name} signature`);
  }
  await fitsPhone(page, 'call detail with a timeline');
  const control = page.locator('[data-testid=event][data-kind=control][data-name="POST /v1/calls"]').first();
  assert.match(await control.textContent(), /201/, 'the edge answered 201');

  // The raw JSON of the hangup callback opens in a new tab, as JSON.
  const hangup = page.locator('[data-testid=event][data-kind=callback][data-name=hangup]').first();
  const [tab] = await Promise.all([
    page.context().waitForEvent('page'),
    hangup.locator('[data-testid=event-raw]').click(),
  ]);
  await tab.waitForLoadState();
  assert.match(tab.url(), new RegExp(`/calls/${encodeURIComponent(id)}/events/\\d+\\.json$`));
  assert.equal(await tab.evaluate(() => document.contentType), 'application/json');
  const raw = JSON.parse(await tab.evaluate(() => document.body.innerText));
  assert.equal(raw.event, 'hangup');
  assert.equal(raw.call_id, id);
  assert.equal(raw.status, 'completed');
  await tab.close();
  await page.context().close();
});
