'use strict';
// Every main page opens behind the login with the banner and the navigation, and (with
// SCREENSHOT_DIR) is captured: status, trunks, DIDs, admin, recordings, audit, clips. At a
// phone's width no page scrolls sideways (call detail and checks with runs: their specs).
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, fitsPhone, login } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

const pages = [
  ['/', 'status', '[data-testid=health]'],
  ['/dids', 'dids', '[data-testid=did-form]'],
  ['/admin', 'admin', 'main h1'],
  ['/recordings', 'recordings', 'main h1'],
  ['/audit', 'audit', '[data-testid=audit]'],
  ['/clips', 'clips', '[data-testid=clip-upload]'],
];

test('main pages render with the banner', async () => {
  const page = await newPage(browser, '192.0.2.71');
  await login(page);
  for (const [p, name, marker] of pages) {
    const resp = await page.goto(env.url + p);
    assert.equal(resp.status(), 200, `${p} answers 200`);
    assert.match(await page.textContent('[data-testid=banner]'), /Test portal: not for production/, `${p} banner`);
    assert.ok(await page.locator(marker).first().isVisible(), `${p} shows ${marker}`);
    assert.equal(await page.locator(`nav a[aria-current=page]`).count(), 1, `${p} marks its nav entry`);
    if (name !== 'status') await shot(page, name); // live-call.test.cjs captures status with a trunk
  }
  await page.context().close();
});

test('no main page is wider than a phone', async () => {
  const page = await newPage(browser, '192.0.2.72');
  await login(page);
  for (const p of ['/', '/trunks', '/trunks/new', '/dids', '/dial', '/calls', '/checks', '/clips', '/recordings', '/admin', '/audit']) {
    const resp = await page.goto(env.url + p);
    assert.equal(resp.status(), 200, `${p} answers 200`);
    await fitsPhone(page, p);
  }
  await page.context().close();
});

test('buttons on the trunk and DID pages are phone-sized tap targets', async () => {
  const page = await newPage(browser, '192.0.2.73');
  await login(page);
  await page.setViewportSize({ width: 390, height: 844 });
  for (const p of ['/trunks', '/trunks/new', '/dids']) {
    await page.goto(env.url + p);
    const small = await page.evaluate(() => [...document.querySelectorAll('main button, main .btn, main label.check')]
      .filter((e) => e.offsetParent !== null && e.getBoundingClientRect().height < 43.5)
      .map((e) => `${e.tagName} "${e.textContent.trim()}" ${e.getBoundingClientRect().height}px`));
    assert.deepEqual(small, [], `${p}: tap targets under 44 px`);
    await shot(page, `phone${p.replace(/\//g, '-')}`);
  }
  await page.context().close();
});
