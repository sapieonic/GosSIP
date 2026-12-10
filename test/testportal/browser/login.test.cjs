'use strict';
// Login, logout, the wrong-password message and the lockout after 5 failures (§9.3).
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, fillLogin, login, submit } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

test('login and logout', async () => {
  const page = await newPage(browser, '192.0.2.11');
  await page.goto(env.url + '/');
  assert.equal(new URL(page.url()).pathname, '/login', 'GET / without a session goes to the login page');
  await shot(page, 'login');
  await login(page);
  assert.match(await page.textContent('[data-testid=banner]'), /Test portal: not for production/);
  await submit(page, '[data-testid=logout]');
  assert.equal(new URL(page.url()).pathname, '/login');
  await page.goto(env.url + '/trunks');
  assert.equal(new URL(page.url()).pathname, '/login', 'the session is gone after logout');
  await page.context().close();
});

test('wrong password shows the message', async () => {
  const page = await newPage(browser, '192.0.2.12');
  await fillLogin(page, env.user, 'not-the-password-at-all');
  assert.equal(new URL(page.url()).pathname, '/login');
  assert.ok(await page.locator('[data-testid=login-error]').isVisible());
  assert.match(await page.textContent('[data-testid=login-error]'), /\S/);
  assert.equal(await page.locator('[data-testid=login-locked]').count(), 0, 'one failure does not lock');
  await page.context().close();
});

test('lockout after 5 failures', async () => {
  const page = await newPage(browser, '192.0.2.13');
  for (let i = 1; i <= 5; i++) {
    await fillLogin(page, env.user, `wrong-${i}`);
    assert.ok(await page.locator('[data-testid=login-error]').isVisible(), `failure ${i} shows the message`);
  }
  // Now even the right password is refused from this address.
  await fillLogin(page, env.user, env.password);
  assert.equal(new URL(page.url()).pathname, '/login');
  assert.ok(await page.locator('[data-testid=login-locked]').isVisible(), 'locked out after 5 failures');
  await page.goto(env.url + '/');
  assert.equal(new URL(page.url()).pathname, '/login', 'no session while locked');

  // Another address is not affected.
  const other = await newPage(browser, '192.0.2.14');
  await login(other);
  await other.context().close();
  await page.context().close();
});
