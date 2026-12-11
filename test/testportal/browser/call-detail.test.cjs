'use strict';
// The call detail timeline (§9.3): the control request and response, ringing, answer, the
// media socket's start, and hangup, each callback with a valid signature; an event's raw
// JSON opens as JSON. Talk is enabled only in browser mode. A call action refused with the
// portal's error box shows it in place.
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, fitsPhone, login, pushTrunk, dial, waitFor, timelineHas, waitFinal } = require('./helpers.cjs');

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
    return (await timelineHas(page, 'callback', 'answer')) && (await timelineHas(page, 'ws', 'start'));
  });
  // Talk is only for browser mode: off in echo mode, on once the mode is changed (Listen
  // keeps going across the change).
  assert.ok(await page.locator('#audio-talk').isDisabled(), 'Talk is off in echo mode');
  assert.ok(await page.locator('#audio-listen').isEnabled(), 'Listen is on');
  await page.click('#audio-listen');
  await waitFor('listening', async () => (await page.getAttribute('#audio', 'data-state')) === 'listening', 10000);
  await page.selectOption('[data-testid=media-mode]', 'browser');
  await page.click('[data-testid=media-change]');
  await waitFor('Talk to switch on', () => page.locator('#audio-talk').isEnabled(), 5000);
  assert.equal(await page.getAttribute('#audio', 'data-state'), 'listening');
  await page.click('#audio-listen');
  // An action refused before it reaches the handler (here an expired form: no CSRF token)
  // answers with the portal's error box only; it shows in #call-messages.
  await page.evaluate(() => {
    document.querySelectorAll('[data-testid=call-actions] input[name=csrf]').forEach((i) => { i.value = 'expired'; });
    document.body.setAttribute('hx-headers', '{}');
  });
  await page.click('[data-testid=mark]');
  await waitFor('the error box', () => page.locator('#call-messages [data-testid=error]').isVisible(), 5000);
  assert.match(await page.textContent('#call-messages [data-testid=error]'), /403/);
  assert.ok(await page.locator('[data-testid=call-detail]').isVisible(), 'the call detail is still shown');
  await page.reload();

  await page.click('[data-testid=hangup]');
  await waitFor('the hang-up request', () => timelineHas(page, 'control', 'DELETE /v1/calls/{id}'), 5000);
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
