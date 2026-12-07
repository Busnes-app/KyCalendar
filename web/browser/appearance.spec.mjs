import { test, expect } from '@playwright/test';

// Own client address so these sign-ins do not spend the shared login budget.
const ownIP = { 'X-Forwarded-For': '203.0.113.26' };

// Text contrast of an element on its nearest opaque background, after transitions finish.
const contrast = (locator) => locator.evaluate(async (el) => {
  while (el.getAnimations().length) await Promise.all(el.getAnimations().map((a) => a.finished.catch(() => {})));
  const g = new OffscreenCanvas(1, 1).getContext('2d');
  const rgba = (css) => { g.clearRect(0, 0, 1, 1); g.fillStyle = css; g.fillRect(0, 0, 1, 1); return [...g.getImageData(0, 0, 1, 1).data]; };
  const lum = (c) => c.slice(0, 3).map((v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; }).reduce((t, v, i) => t + v * [0.2126, 0.7152, 0.0722][i], 0);
  let bg = null;
  for (let e = el; e && !bg; e = e.parentElement) { const c = rgba(getComputedStyle(e).backgroundColor); if (c[3] === 255) bg = c; }
  const [hi, lo] = [lum(rgba(getComputedStyle(el).color)), lum(bg ?? [255, 255, 255])].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
});

test('Appearance: pair cards, fixed halves, OS-following pairs and the return to Busnes', async ({ browser }, testInfo) => {
  const { viewport, colorScheme } = testInfo.project.use;
  const context = await browser.newContext({ extraHTTPHeaders: ownIP, viewport, colorScheme });
  const page = await context.newPage();
  const violations = [];
  page.on('console', (m) => { if (/Content Security Policy|violates.*directive/i.test(m.text())) violations.push(m.text()); });
  await page.goto('/');
  await page.getByLabel('Username', { exact: true }).fill('walter');
  await page.locator('input[type=password]').fill('WalterUpdated456!');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.locator('.fc')).toBeVisible();
  const nav = page.getByRole('navigation', { name: 'Primary' });
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  await page.getByRole('menu', { name: 'Settings' }).getByRole('menuitem', { name: 'Appearance', exact: true }).click();
  const tabs = page.getByRole('navigation', { name: 'Settings sections' });
  await expect(tabs.getByRole('link', { name: 'Appearance', exact: true })).toHaveAttribute('aria-current', 'page');
  const choice = (pair, mode) => page.getByRole('group', { name: pair, exact: true }).getByRole('radio', { name: new RegExp(`^${mode}`) });
  for (const pair of ['Busnes', 'Matter', 'Keystone', 'Forest', 'Damson', 'Nord']) await expect(page.getByRole('group', { name: pair, exact: true }).getByRole('radio')).toHaveCount(3);
  await expect(page.getByRole('group', { name: 'Heather', exact: true })).toHaveCount(0);
  const system = choice('Busnes', 'Match system');
  await expect(system).toBeChecked();

  // Arrow keys move the one native group's selection, which applies and saves straight away.
  await system.focus();
  await page.keyboard.press('ArrowRight');
  const light = choice('Busnes', 'Light');
  await expect(light).toBeChecked();
  await expect(light).toBeFocused();
  await expect(light.locator('..')).toHaveCSS('outline-style', 'solid');
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);

  // A fixed light suite half: idle and hovered navigation rows stay readable.
  await choice('Forest', 'Light').check();
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(243, 246, 239)');
  for (const [name, row] of [['Calendar', nav.getByRole('button', { name: 'Calendar', exact: true })], ['Booking pages tab', tabs.getByRole('link', { name: 'Booking pages', exact: true })]]) {
    await page.mouse.move(0, 0);
    const idle = await contrast(row);
    await row.hover();
    const hover = await contrast(row);
    testInfo.annotations.push({ type: `Forest Light ${name}`, description: `idle ${idle.toFixed(2)}, hover ${hover.toFixed(2)}` });
    expect(idle).toBeGreaterThanOrEqual(4.5);
    expect(hover).toBeGreaterThanOrEqual(4.5);
  }
  // The section's address survives a reload.
  await page.reload();
  await expect(tabs.getByRole('link', { name: 'Appearance', exact: true })).toHaveAttribute('aria-current', 'page');
  await expect(choice('Forest', 'Light')).toBeChecked();

  // A pair following the OS re-resolves when the scheme changes, without a reload.
  await choice('Keystone', 'Match system').check();
  await page.emulateMedia({ colorScheme: 'light' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(244, 244, 249)');
  await page.emulateMedia({ colorScheme: 'dark' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(19, 20, 31)');
  expect(await page.evaluate(() => localStorage.getItem('ky_theme'))).toBe('keystone-pair');

  // Back to Busnes Dark: the inline palette and colour scheme give way to the shared tokens.
  await choice('Busnes', 'Dark').check();
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(24, 35, 38)');
  expect(await page.evaluate(() => [document.documentElement.style.getPropertyValue('--bg'), getComputedStyle(document.documentElement).colorScheme])).toEqual(['', 'dark']);

  // Match system follows the device again.
  await system.check();
  await page.emulateMedia({ colorScheme: 'light' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(248, 246, 240)');
  await page.emulateMedia({ colorScheme: 'dark' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(24, 35, 38)');
  expect(violations).toEqual([]);
  await context.close();
});
