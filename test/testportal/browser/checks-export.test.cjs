'use strict';
// Guided checks (§9.3): run the busy check, mark it pass, download export.md; its table
// header row equals the one in docs/spike-checklist.md §5.
const fs = require('node:fs');
const path = require('node:path');
const { test, before, after } = require('node:test');
const { assert, env, launch, newPage, shot, fitsPhone, login, pushTrunk, submit, waitFinal } = require('./helpers.cjs');

let browser;
before(async () => { browser = await launch(); });
after(async () => { await browser?.close(); });

// specHeader returns the header row of the results table in docs/spike-checklist.md §5
// (TestBrowser runs node from the repository root).
function specHeader() {
  const doc = fs.readFileSync(path.join(process.cwd(), 'docs', 'spike-checklist.md'), 'utf8');
  const sec = doc.slice(doc.indexOf('## 5. Results table'));
  const line = sec.split('\n').find((l) => l.startsWith('| # |'));
  assert.ok(line, 'docs/spike-checklist.md §5 has a table header');
  return line;
}

test('run busy, mark pass, export.md', async () => {
  const page = await newPage(browser, '192.0.2.61');
  await login(page);
  await pushTrunk(page, 'checks');

  await page.goto(env.url + '/checks');
  const busy = page.locator('[data-testid=check][data-check-id=busy]');
  assert.equal(await busy.locator('[data-testid=check-number]').inputValue(), '+919990000002', 'number prefilled from CHECK_NUMBERS');
  await busy.locator('input[name=from]').fill('+918045671234');
  await busy.locator('select[name=trunk_id]').selectOption('checks');
  await submit(page, '[data-testid=check][data-check-id=busy] [data-testid=check-run]');
  const m = /^\/calls\/([^/]+)$/.exec(new URL(page.url()).pathname);
  assert.ok(m, `run ended at ${page.url()}: ${(await page.innerText('main')).slice(0, 1500)}`);
  const id = decodeURIComponent(m[1]);
  await waitFinal(page);
  assert.match((await page.innerText('[data-testid=call-final]')).replace(/\s+/g, ' '), /status busy/);

  await page.goto(env.url + '/checks');
  const run = busy.locator('[data-testid=run]').filter({ hasText: id }).first();
  assert.ok(await run.isVisible(), 'the run is listed under the busy check');
  assert.equal(await run.getAttribute('data-auto'), 'match', 'the portal compares edge truth with the expected outcome');
  // The verdict and notes are labelled (found by their labels, as a screen reader would).
  await run.getByLabel('Verdict').selectOption('pass');
  await run.getByLabel('Notes').fill('busy seen in the browser');
  await submit(page, `[data-testid=run][data-run-id="${await run.getAttribute('data-run-id')}"] [data-testid=run-save]`);
  await shot(page, 'checks');
  await fitsPhone(page, '/checks with a run');

  const [download] = await Promise.all([page.waitForEvent('download'), page.click('[data-testid=export-md]')]);
  const file = await download.path();
  const md = fs.readFileSync(file, 'utf8');
  const header = md.split('\n').find((l) => l.startsWith('| # |'));
  assert.equal(header, specHeader());
  assert.equal(header, '| # | Check | GosSIP assumption | Observed (verbatim headers, codes, times) | Evidence (pcap, time, call_id) | Result (pass / setting / action) |');
  const row = md.split('\n').find((l) => l.startsWith('| 2.14 | Busy'));
  assert.ok(row && row.includes(id) && row.includes('pass') && row.includes('busy seen in the browser'), `2.14 Busy row: ${row}`);
  assert.match(md, /^Trunk: .* GosSIP version \/ boot id: /m, 'export header line');
  await page.context().close();
});
