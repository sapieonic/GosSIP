'use strict';
// Shared helpers of the browser specs (docs/test-portal-design.md §9.3). TestBrowser in
// test/testportal starts the stack and sets the environment:
//   PORTAL_URL, PORTAL_USER, PORTAL_PASSWORD   the portal and its login
//   SIMTRUNK_HOOK, SIMTRUNK_SIP               the simulated trunk's hook URL and SIP ip:port
//   SCREENSHOT_DIR                            when set, screenshots of the main pages go there
// Each spec logs in on its own, from its own client address (X-Forwarded-For, which the
// portal believes from loopback), so that one spec's failed logins never lock another out.

const assert = require('node:assert/strict');
const path = require('node:path');
const { chromium } = require('playwright');

function need(name) {
  const v = process.env[name];
  if (!v) throw new Error(`${name} is not set: run the specs through TestBrowser (make testportal-e2e)`);
  return v;
}

const env = {
  url: need('PORTAL_URL'),
  user: need('PORTAL_USER'),
  password: need('PORTAL_PASSWORD'),
  hook: process.env.SIMTRUNK_HOOK || '',
  sip: process.env.SIMTRUNK_SIP || '127.0.0.2:5070',
  shots: process.env.SCREENSHOT_DIR || '',
};

async function launch() {
  return chromium.launch({
    args: ['--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', '--autoplay-policy=no-user-gesture-required'],
  });
}

// newPage opens a page in a fresh context (own cookies) seen by the portal as clientIP.
async function newPage(browser, clientIP) {
  const context = await browser.newContext({
    viewport: { width: 1280, height: 900 },
    deviceScaleFactor: 2,
    extraHTTPHeaders: { 'X-Forwarded-For': clientIP },
    acceptDownloads: true,
  });
  await context.grantPermissions(['microphone'], { origin: env.url });
  const page = await context.newPage();
  page.on('pageerror', (e) => console.log(`[page error] ${e.message}`));
  return page;
}

// shot saves a full-page screenshot as SCREENSHOT_DIR/<name>.png (no-op without the dir).
async function shot(page, name) {
  if (!env.shots) return;
  await page.screenshot({ path: path.join(env.shots, `${name}.png`), fullPage: true });
}

// fitsPhone asserts that the current page, at a phone's viewport (390 x 844), is no wider
// than the screen: nothing scrolls sideways except inside a .table-wrap. It restores the
// desktop viewport afterwards.
async function fitsPhone(page, what) {
  await page.setViewportSize({ width: 390, height: 844 });
  try {
    const { sw, iw } = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, iw: window.innerWidth }));
    assert.ok(sw <= iw, `${what} is ${sw} px wide at a 390 px viewport (scrolls sideways)`);
  } finally {
    await page.setViewportSize({ width: 1280, height: 900 });
  }
}

async function fillLogin(page, user, password) {
  await page.goto(env.url + '/login');
  await page.fill('input[name=username]', user);
  await page.fill('input[name=password]', password);
  await Promise.all([page.waitForNavigation(), page.click('[data-testid=login-submit]')]);
}

async function login(page) {
  await fillLogin(page, env.user, env.password);
  assert.equal(new URL(page.url()).pathname, '/', `login ended at ${page.url()}`);
  assert.equal((await page.textContent('[data-testid=user]')).trim(), env.user);
}

// submit clicks a submit button and waits for the page it leads to.
async function submit(page, selector) {
  await Promise.all([page.waitForNavigation(), page.click(selector)]);
}

// pushTrunk fills the new trunk form for the simulated trunk (ip authentication) and saves.
async function pushTrunk(page, id, { screenshotForm = false } = {}) {
  const [host, port] = env.sip.split(':');
  await page.goto(env.url + '/trunks/new');
  const form = page.locator('[data-testid=trunk-form]');
  await form.locator('[name=id]').fill(id);
  await form.locator('[name=host]').fill(host);
  await form.locator('[name=port]').fill(port);
  await form.locator('[name=transport]').selectOption('udp');
  await form.locator('[name=auth_mode]').selectOption('ip');
  await form.locator('[name=number_format]').selectOption('e164_plus');
  await form.locator('[name=caller_id_header]').selectOption('from');
  await form.locator('[name=allowed_prefixes]').fill('+91');
  await form.locator('[name=inbound_source_cidrs]').fill(host + '/32');
  await form.locator('[name=max_channels]').fill('4');
  await form.locator('[name=cps]').fill('5');
  await form.locator('[name=options_enabled]').selectOption('false');
  if (screenshotForm) await shot(page, 'trunk-form');
  await submit(page, '[data-testid=trunk-form] button[type=submit]');
  // Saved: the portal redirects to the list (POST-redirect-GET), the trunk's row in view.
  assert.equal(new URL(page.url()).pathname, '/trunks', `trunk ${id} not saved: ${await page.textContent('main')}`);
  assert.ok(await page.locator(`[data-testid=trunk-${id}]`).isVisible(), `trunk ${id} not listed`);
  assert.match(await page.textContent(`[data-testid=trunk-${id}]`), /desired/);
}

// dial fills the dial form and returns the call id from the call page it leads to.
async function dial(page, { to, trunk, mode = 'echo' }) {
  await page.goto(env.url + '/dial');
  await page.fill('[data-testid=dial-to]', to);
  await page.fill('[data-testid=dial-from]', '+918045671234');
  await page.selectOption('[data-testid=dial-trunk]', trunk);
  await page.selectOption('[data-testid=dial-mode]', mode);
  await submit(page, '[data-testid=dial-submit]');
  const m = /^\/calls\/([^/]+)$/.exec(new URL(page.url()).pathname);
  assert.ok(m, `dial ended at ${page.url()}: ${await page.textContent('main')}`);
  return decodeURIComponent(m[1]);
}

// waitFor polls fn (async, returns truthy when done) every interval ms for up to ms.
async function waitFor(what, fn, ms = 15000, interval = 250) {
  const end = Date.now() + ms;
  let last;
  for (;;) {
    last = await fn();
    if (last) return last;
    if (Date.now() > end) throw new Error(`timed out after ${ms} ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, interval));
  }
}

// timelineHas reports whether the call page shows an event of kind and name.
async function timelineHas(page, kind, name) {
  return (await page.locator(`[data-testid=event][data-kind="${kind}"][data-name="${name}"]`).count()) > 0;
}

// waitFinal reloads the call page until the final outcome shows.
async function waitFinal(page, ms = 15000) {
  await waitFor('the call to end', async () => {
    await page.reload();
    return page.locator('[data-testid=call-final]').isVisible();
  }, ms, 500);
}

module.exports = { assert, env, launch, newPage, shot, fitsPhone, fillLogin, login, submit, pushTrunk, dial, waitFor, timelineHas, waitFinal };
