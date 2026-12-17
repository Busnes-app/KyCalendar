import { test, expect } from '@playwright/test';
import { readFile } from 'node:fs/promises';
import { enrolledBrowserAccount } from './calendar-account-fixture.mjs';

const krotri = process.env.KY_BROWSER_BRAND === 'krotri';
const brand = JSON.parse(await readFile(new URL(`../src/ky-ui/brand-build${krotri ? '-krotri' : ''}.json`, import.meta.url)));
// ky-launch#11, written out so a drift in the vendored profile fails here too.
const want = krotri
  ? { title: 'Krotri Calendar', line: 'Krotri, built on Ky Technologies.', theme: 'heather' }
  : { title: 'KyCalendar', line: 'Built on Ky Technologies.', theme: 'busnes' };

async function checkFooter(page, auth) {
  const footer = page.locator('.ky-legal-footer');
  const line = footer.locator('.ky-legal-line');
  await expect(line).toHaveText(brand.strings.operatorLine);
  await expect(footer.getByRole('link')).toHaveCount(krotri ? 2 : 0);
  if (krotri) {
    await expect(footer.getByRole('note')).toHaveText("Code not verified: you're trusting Krotri's server for this page.");
    for (const [label, href] of [['EULA', brand.legal.eula], ['Privacy Policy', brand.legal.privacy]]) {
      const link = footer.getByRole('link', { name: label, exact: true });
      await expect(link).toHaveAttribute('href', href);
      await expect(link).toHaveAttribute('target', '_blank');
      await expect(link).toHaveAttribute('rel', 'noopener noreferrer');
      await page.keyboard.press('Tab');
      await link.focus();
      await expect(link).toHaveCSS('outline-style', 'solid');
    }
  }
  if (!auth) {
    // The shell rule: last child of the main column, never under the sidebar.
    await expect(page.locator('.ky-content > .ky-legal-footer:last-child')).toHaveCount(1);
    const [side, foot] = await Promise.all([page.locator('.ky-sidebar').boundingBox(), footer.boundingBox()]);
    if (page.viewportSize().width > 720) expect(foot.x).toBeGreaterThanOrEqual(side.x + side.width - 1);
    else expect(foot.y).toBeGreaterThanOrEqual(side.y + side.height - 1);
  }
  await page.evaluate(() => document.fonts.ready);
  const metrics = await line.evaluate(el => {
    const range = document.createRange();
    range.selectNodeContents(el);
    const footer = el.closest('footer');
    const ctx = document.createElement('canvas').getContext('2d', { willReadFrequently: true });
    const luminance = color => {
      ctx.clearRect(0, 0, 1, 1); ctx.fillStyle = color; ctx.fillRect(0, 0, 1, 1);
      return [...ctx.getImageData(0, 0, 1, 1).data].slice(0, 3).map(v => v / 255)
        .map(v => v <= .04045 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4)
        .reduce((sum, v, i) => sum + v * [.2126, .7152, .0722][i], 0);
    };
    const [ink, bg] = [luminance(getComputedStyle(el).color), luminance(getComputedStyle(footer).backgroundColor)];
    return {
      lines: range.getClientRects().length,
      bottomGap: document.documentElement.scrollHeight - (footer.getBoundingClientRect().bottom + scrollY),
      clipped: el.scrollWidth > el.clientWidth || el.scrollHeight > el.clientHeight,
      pageOverflow: document.documentElement.scrollWidth > innerWidth,
      contrast: (Math.max(ink, bg) + .05) / (Math.min(ink, bg) + .05),
    };
  });
  expect(metrics.lines).toBe(1);
  expect(metrics.clipped).toBe(false);
  expect(metrics.pageOverflow).toBe(false);
  expect(Math.abs(metrics.bottomGap)).toBeLessThanOrEqual(auth ? 17 : 1);
  expect(metrics.contrast).toBeGreaterThanOrEqual(4.5);
}

test('selected build footer on real sign-in and calendar pages', async ({ page, context }, testInfo) => {
  await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.54' });
  // The hosted build runs only where sign-in is single sign-on, onto sealed calendars.
  if (krotri) await page.route('**/api/settings', async route => {
    const real = await route.fetch();
    await route.fulfill({ response: real, json: { ...await real.json(), sso_required: true } });
  });
  const response = await page.goto('/');
  expect(response.headers()['content-security-policy']).toContain("script-src 'self'");
  await expect(page).toHaveTitle(brand.products.kycalendar.title);
  await expect(page).toHaveTitle(want.title);
  expect((await page.locator('.ky-legal-line').textContent()).replace(/\u00a0/g, ' ')).toBe(want.line);
  // The profile's default theme, following the OS, until the user chooses.
  await expect(page.locator('html')).toHaveAttribute('data-theme', `${want.theme}-${testInfo.project.use.colorScheme}`);
  await checkFooter(page, true);
  await page.screenshot({ path: testInfo.outputPath('legal-signin.png'), fullPage: true });
  if (krotri) {
    await page.unroute('**/api/settings');
    await enrolledBrowserAccount(context, page);
    await page.goto('/');
    await expect(page.locator('.fc')).toBeVisible();
  } else {
    await page.getByLabel('Username', { exact: true }).fill('walter');
    await page.getByLabel('Password', { exact: true }).fill('WalterUpdated456!');
    await page.getByRole('button', { name: 'Sign in', exact: true }).click();
    await expect(page.getByRole('button', { name: 'New event', exact: true })).toBeVisible();
  }
  await checkFooter(page, false);
  await page.screenshot({ path: testInfo.outputPath('legal-calendar.png'), fullPage: true });
});

test('320px and 200% text keeps legal names together without clipping', async ({ page }) => {
  test.skip(!krotri, 'the Ky profile has neither the hosted operator nor legal links');
  await page.setViewportSize({ width: 320, height: 900 });
  await page.goto('/');
  await expect(page.locator('.ky-legal-line')).toBeVisible();
  await page.evaluate(() => { document.documentElement.style.fontSize = '200%'; });
  const metrics = await page.locator('.ky-legal-line').evaluate(el => {
    const rects = ['Ky Technologies'].map(name => {
      const start = el.textContent.indexOf(name);
      const range = document.createRange();
      range.setStart(el.firstChild, start);
      range.setEnd(el.firstChild, start + name.length);
      return [...range.getClientRects()].map(rect => ({ left: rect.left, right: rect.right }));
    });
    return {
      rects,
      size: parseFloat(getComputedStyle(el).fontSize),
      pageOverflow: document.documentElement.scrollWidth > innerWidth,
      clipped: el.scrollWidth > el.clientWidth || el.scrollHeight > el.clientHeight,
    };
  });
  expect(metrics.size).toBeGreaterThanOrEqual(20);
  expect(metrics.clipped).toBe(false);
  expect(metrics.pageOverflow).toBe(false);
  for (const rects of metrics.rects) {
    expect(rects).toHaveLength(1);
    expect(rects[0].left).toBeGreaterThanOrEqual(0);
    expect(rects[0].right).toBeLessThanOrEqual(320);
  }
});
