'use strict';
// A live call in browser mode (§9.3): push the sim trunk, dial the answering number, Listen
// (a double click counts once) and Talk with Chromium's fake microphone (a beep); the trunk
// echoes it back through the edge and the portal, so the played audio's RMS (data-rx-rms)
// rises. Then a mark, whose
// echo shows in the timeline, and hang up.
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, login, pushTrunk, dial, submit, waitFor, timelineHas, waitFinal } = require('./helpers.cjs');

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
  await shot(list, 'calls');
  await list.close();

  // Mark: the edge echoes it back on the media socket.
  await submit(page, '[data-testid=mark]');
  await waitFor('the mark echo', async () => {
    await page.reload();
    return timelineHas(page, 'ws', 'mark');
  }, 10000, 500);

  await submit(page, '[data-testid=hangup]');
  await waitFinal(page);
  const final = (await page.innerText('[data-testid=call-final]')).replace(/\s+/g, ' ');
  assert.match(final, /status completed/, final);
  assert.match(final, /ended_by local/, final);
  await shot(page, 'call-detail');
  await page.context().close();
});
