'use strict';
// A live call in browser mode (§9.3): push the sim trunk, dial the answering number, Listen
// (a double click counts once) and Talk with Chromium's fake microphone (a beep); the trunk
// echoes it back through the edge and the portal, so the played audio's RMS (data-rx-rms)
// rises. Then Mark (its echo shows in the timeline), Clear, Change mode and Start recording
// (refused: no bucket) without leaving the page, the audio still going, and hang up.
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, fitsPhone, login, pushTrunk, dial, waitFor, timelineHas, waitFinal } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

test('browser mode call: talk, hear the echo, mark, hang up', async () => {
  const page = await newPage(browser, '192.0.2.41');
  await login(page);
  await shot(page, 'status');
  await pushTrunk(page, 'web', { screenshotForm: true });
  await page.goto(env.url + '/trunks');
  assert.ok(await page.locator('[data-testid=trunk-web]').isVisible());
  await shot(page, 'trunks');

  const id = await dial(page, { to: '+919990000001', trunk: 'web', mode: 'browser' });
  await waitFor('answer and start', async () => {
    await page.reload();
    return (await timelineHas(page, 'callback', 'answer')) && (await timelineHas(page, 'ws', 'start'));
  });

  // A double click on Listen counts once: it ends listening, not "audio not available".
  await page.dblclick('#audio-listen');
  await waitFor('listening', async () => (await page.getAttribute('#audio', 'data-state')) === 'listening', 10000);
  await page.waitForTimeout(500);
  assert.equal(await page.getAttribute('#audio', 'data-state'), 'listening', `after a double click: ${await page.textContent('#audio-status')}`);
  // Talk then Listen in quick succession: the later click wins.
  await page.click('#audio-talk');
  await page.click('#audio-listen');
  await waitFor('listening again', async () => (await page.getAttribute('#audio', 'data-state')) === 'listening', 10000);
  await page.waitForTimeout(500);
  assert.equal(await page.getAttribute('#audio', 'data-state'), 'listening', `after Talk then Listen: ${await page.textContent('#audio-status')}`);
  await page.click('#audio-talk');
  await waitFor('talking', async () => (await page.getAttribute('#audio', 'data-state')) === 'talking', 10000);
  const rms = await waitFor('the echoed beep (data-rx-rms > 0.01)', async () => {
    const v = parseFloat((await page.getAttribute('#audio', 'data-rx-rms')) || '0');
    return v > 0.01 ? v : 0;
  }, 15000, 200);
  const tx = parseInt((await page.getAttribute('#audio', 'data-tx-frames')) || '0', 10);
  assert.ok(tx > 0, 'microphone frames were sent');
  console.log(`rx rms ${rms}, tx frames ${tx}`);

  // The live calls page, while the call is up (another tab of the same session).
  const list = await page.context().newPage();
  await list.goto(env.url + '/calls');
  assert.ok(await list.locator(`[data-testid=call-row][data-call-id="${id}"]`).first().isVisible());
  // The list is polled every 2 s; a focused link keeps the focus (keyboard users).
  await list.locator(`[data-testid=call-row][data-call-id="${id}"] a`).first().focus();
  await list.waitForResponse((r) => r.url().endsWith('/partials/calls'), { timeout: 5000 });
  await list.waitForTimeout(200);
  assert.equal(await list.evaluate(() => document.activeElement && document.activeElement.getAttribute('href')),
    `/calls/${encodeURIComponent(id)}`, 'focus kept on the call link across a poll');
  await shot(list, 'calls');
  await list.close();

  // The timeline is polled too; a focused raw JSON link keeps the focus.
  const raw = page.locator('[data-testid=event-raw]').first();
  const rawID = await raw.getAttribute('id');
  await raw.focus();
  await page.waitForResponse((r) => r.url().includes('/partials/calls/'), { timeout: 5000 });
  await page.waitForTimeout(200);
  assert.equal(await page.evaluate(() => document.activeElement && document.activeElement.id), rawID, 'focus kept on the timeline link');

  // The call actions post with htmx: the page is not reloaded and the audio keeps going.
  await page.evaluate(() => { window.tpNoReload = true; });
  const audioUp = async (what) => {
    assert.equal(await page.getAttribute('#audio', 'data-state'), 'talking', `audio after ${what}: ${await page.textContent('#audio-status')}`);
    assert.equal(await page.evaluate(() => window.tpNoReload), true, `${what} reloaded the page`);
  };
  // Mark: the edge echoes it back on the media socket; the polled timeline shows it.
  await page.click('[data-testid=mark]');
  await waitFor('the mark action', () => timelineHas(page, 'action', 'mark'), 5000);
  await waitFor('the mark echo', () => timelineHas(page, 'ws', 'mark'), 10000);
  await audioUp('Mark');
  await page.click('[data-testid=clear]');
  await waitFor('the clear action', () => timelineHas(page, 'action', 'clear'), 5000);
  await audioUp('Clear');
  await page.selectOption('[data-testid=media-mode]', 'silence');
  await page.click('[data-testid=media-change]');
  await waitFor('the mode change', () => timelineHas(page, 'action', 'media.mode'), 5000);
  await audioUp('Change mode');
  // A refused action shows the edge's answer verbatim (no recording bucket on this edge).
  await page.click('[data-testid=record]');
  await waitFor('the edge error', () => page.locator('#call-messages [data-testid=edge-error]').isVisible(), 5000);
  console.log(`record: ${(await page.innerText('#call-messages')).replace(/\s+/g, ' ').slice(0, 200)}`);
  assert.notEqual((await page.textContent('#call-messages [data-testid=edge-error-code]')).trim(), '', 'the edge error code');
  assert.ok(await page.locator('#call-messages [data-testid=edge-error-hint]').isVisible(), 'the no_recording_bucket hint');
  await audioUp('Start recording');
  await fitsPhone(page, 'call detail with an edge error');

  await page.click('[data-testid=hangup]');
  await waitFor('the hang-up request', () => timelineHas(page, 'control', 'DELETE /v1/calls/{id}'), 5000);
  // A poll brings the end: the actions and the audio are switched off without a reload.
  await waitFor('the actions to switch off', () => page.locator('[data-testid=hangup]').isDisabled(), 15000);
  assert.ok(await page.locator('#audio-listen').isDisabled(), 'Listen is off after the end');
  assert.ok(await page.locator('[data-testid=call-ended-note]').isVisible(), 'the "call has ended" note');
  assert.equal(await page.evaluate(() => window.tpNoReload), true, 'no reload');
  await waitFinal(page);
  const final = (await page.innerText('[data-testid=call-final]')).replace(/\s+/g, ' ');
  assert.match(final, /status completed/, final);
  assert.match(final, /ended_by local/, final);
  assert.ok(await page.locator('[data-testid=mark]').isDisabled(), 'an ended call renders its actions off');
  await shot(page, 'call-detail');
  await page.context().close();
});
