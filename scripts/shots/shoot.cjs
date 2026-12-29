#!/usr/bin/env node
// Takes the documentation screenshots from a running demo instance
// (scripts/demo-up.sh). Runs inside the official playwright container,
// started by scripts/shots/run-shots.sh:
//
//   node /scripts/shoot.cjs
//
// Env:
//   MANAGER_URL     manager base URL inside the demo network (default http://manager:8080)
//   NTFY_URL        ntfy base URL inside the demo network (default http://ntfy)
//   OUT_DIR         output directory (default /shots)
//   JOB_PATH        job page path of a finished website backup (/jobs/...)
//   SNAPSHOT        full snapshot id for the restore page
//   NAS_REPO        repository id of the foreign "nas" repo for the import shot
//   DEMO_USER / DEMO_PASSWORD   login (default admin / demo-admin-password)
//   ONLY            comma-separated shot names to take (default: all)
const { chromium } = require('playwright');
const fs = require('fs');
const path = require('path');

const MANAGER = (process.env.MANAGER_URL || 'http://manager:8080').replace(/\/+$/, '');
const NTFY = (process.env.NTFY_URL || 'http://ntfy').replace(/\/+$/, '');
const OUT = process.env.OUT_DIR || '/shots';
const JOB = process.env.JOB_PATH || '';
const SNAP = process.env.SNAPSHOT || '';
const NAS_REPO = process.env.NAS_REPO || '2';
const USER = process.env.DEMO_USER || 'admin';
const PASS = process.env.DEMO_PASSWORD || 'demo-admin-password';
const ONLY = process.env.ONLY ? process.env.ONLY.split(',').map(s => s.trim()) : null;

fs.mkdirSync(OUT, { recursive: true });

const wanted = name => !ONLY || ONLY.includes(name);

async function snap(page, name, opts = {}) {
  if (!wanted(name)) return;
  const file = path.join(OUT, name + '.png');
  await page.screenshot({ path: file, ...opts });
  console.log(`ok ${name}.png (${Math.round(fs.statSync(file).size / 1024)} kB)`);
}

// Wait until htmx has resolved its load-triggered swaps: no "…" placeholders
// and no "Looking for …" attention text left in main.
async function settle(page, ms = 400) {
  await page.waitForFunction(() => {
    const els = [...document.querySelectorAll('main [hx-get], main [hx-post]')];
    return els.every(el => !/^\s*(…|\.\.\.)\s*$/.test(el.textContent) &&
      !el.textContent.includes('Looking for'));
  }, null, { timeout: 8000 }).catch(() => console.log('warn: settle timeout'));
  await page.waitForTimeout(ms);
}

async function open(page, url) {
  await page.goto(MANAGER + url, { waitUntil: 'load' });
  await settle(page);
}

async function main() {
  const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage'] });

  // ---- desktop shots (1280 wide; overview 1440 like the previous docs shot) ----
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const page = await ctx.newPage();
  page.setDefaultTimeout(30000);

  // log in through the real form
  await page.goto(MANAGER + '/login', { waitUntil: 'load' });
  await page.fill('input[name=username]', USER);
  await page.fill('input[name=password]', PASS);
  await Promise.all([
    page.waitForURL(u => !u.pathname.endsWith('/login'), { timeout: 15000 }),
    page.click('button[type=submit]'),
  ]);
  console.log('ok login');

  await page.setViewportSize({ width: 1440, height: 900 });
  await open(page, '/');
  await snap(page, 'overview', { fullPage: true });
  await page.setViewportSize({ width: 1280, height: 800 });

  await open(page, '/stacks/website');
  await snap(page, 'status', { fullPage: true });

  // logs — live SSE stream; wait for streamed lines, viewport shot
  await page.goto(MANAGER + '/stacks/website/logs', { waitUntil: 'load' });
  const t0 = Date.now();
  await page.waitForFunction(() => {
    const log = document.querySelector('#stack-log');
    return log && (log.textContent.trim().length > 300 || log.childElementCount >= 3);
  }, null, { timeout: 15000 }).catch(async () => {
    const len = await page.evaluate(() =>
      document.querySelector('#stack-log')?.textContent.trim().length ?? -1);
    console.log(`warn: log lines timeout (len=${len} after ${Date.now() - t0}ms)`);
  });
  await page.waitForTimeout(500);
  await snap(page, 'logs');

  await open(page, '/stacks/website/backups');
  await snap(page, 'backups', { fullPage: true });

  if (JOB && wanted('job-log')) {
    await page.goto(MANAGER + JOB, { waitUntil: 'load' });
    await page.waitForFunction(() => {
      const log = document.querySelector('#job-log');
      return log && log.textContent.trim().length > 200;
    }, null, { timeout: 20000 }).catch(() => console.log('warn: job log timeout'));
    await page.waitForTimeout(400);
    await snap(page, 'job-log', { fullPage: true });
  }

  await open(page, '/admin/repositories');
  await snap(page, 'repositories', { fullPage: true });

  // schedules — full-width clip of the Schedules card on the settings tab
  await open(page, '/stacks/website/settings');
  if (wanted('schedules')) {
    const card = page.locator('main section', {
      has: page.locator('h2', { hasText: 'Schedules' }),
    }).first();
    const box = await card.boundingBox();
    await page.screenshot({
      path: path.join(OUT, 'schedules.png'),
      fullPage: true,
      clip: { x: 0, y: box.y, width: 1280, height: box.height },
    });
    console.log('ok schedules.png (clip shot)');
  }

  // import — step 1: choose the foreign repository, submit, wait for candidates
  await open(page, '/admin/import');
  if (wanted('import')) {
    await page.selectOption('select[name=repository]', NAS_REPO);
    await Promise.all([
      page.waitForNavigation({ waitUntil: 'load', timeout: 20000 }),
      page.locator('form[action="/admin/import"]').first()
        .locator('button[type=submit]').click(),
    ]).catch(() => console.log('warn: import submit did not navigate'));
    await page.waitForFunction(() => document.body.textContent.includes('Stacks in the repository'),
      null, { timeout: 20000 })
      .catch(() => console.log('warn: import candidates timeout'));
    await settle(page);
    await snap(page, 'import', { fullPage: true });
  }

  if (SNAP && wanted('restore')) {
    await open(page, '/stacks/website/restore?snapshot=' + SNAP);
    await snap(page, 'restore', { fullPage: true });
  }

  await open(page, '/stacks/website/update');
  await snap(page, 'update', { fullPage: true });

  await open(page, '/admin/users');
  await snap(page, 'users'); // viewport shot, like the previous docs shot

  await open(page, '/admin/host?preview=1');
  await snap(page, 'host-cleanup', { fullPage: true });

  // compose editor — the multi-file editor (compose.yml + .env tabs)
  await open(page, '/stacks/website/compose');
  await page.waitForSelector('#tab-compose', { timeout: 10000 })
    .catch(() => console.log('warn: compose tabs timeout'));
  await snap(page, 'compose-editor', { fullPage: true });
  if (wanted('compose-editor-env')) {
    await page.click('#tab-env');
    await page.waitForTimeout(300);
    await snap(page, 'compose-editor-env', { fullPage: true });
  }

  await ctx.close();

  // ---- phone shot: ntfy web app on the homelab-backups topic ----
  // locale/timezone are set explicitly: the container has no system locales,
  // and the ntfy web app crashes (RangeError) without a valid Intl locale.
  const phone = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 2,
    isMobile: true,
    hasTouch: true,
    locale: 'en-US',
    timezoneId: 'Europe/Berlin',
  });
  const m = await phone.newPage();
  await m.goto(NTFY + '/homelab-backups', { waitUntil: 'load' });
  await m.waitForFunction(() => document.body.textContent.includes('Backup failed'),
    null, { timeout: 30000 }).catch(() => console.log('warn: ntfy message timeout'));
  await m.waitForTimeout(800);
  await snap(m, 'notification');
  await phone.close();

  await browser.close();
  console.log('done');
}

main().catch(e => { console.error(e); process.exit(1); });
