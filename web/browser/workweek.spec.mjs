import { test, expect } from '@playwright/test';

const ownIP = { 'X-Forwarded-For': '203.0.113.94' };

// Work week sits beside Week in the view switch, shows Monday to Friday of the week's time grid,
// and the page opens on it again after a reload.
test('work week: five weekday columns, kept across a reload', async ({ browser }, testInfo) => {
  const { viewport, colorScheme } = testInfo.project.use;
  const context = await browser.newContext({ extraHTTPHeaders: ownIP, viewport, colorScheme });
  const page = await context.newPage();
  await page.goto('/');
  await page.getByLabel('Username', { exact: true }).fill('walter');
  await page.locator('input[type=password]').fill('WalterUpdated456!');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.locator(viewport.width <= 720 ? '.fc-listWeek-view' : '.fc-timeGridWeek-view')).toBeVisible();

  const views = await page.locator('.fc-toolbar-chunk:last-child .fc-button-group .fc-button').allTextContents();
  expect(views).toEqual(['month', 'week', 'Work week', 'day', 'list']);
  await page.getByRole('button', { name: 'Work week', exact: true }).click();

  const fiveDays = async () => {
    await expect(page.locator('.fc-timeGridWorkWeek-view')).toBeVisible();
    const heads = page.locator('.fc-timeGridWorkWeek-view .fc-col-header-cell');
    await expect(heads).toHaveCount(5);
    const days = await heads.evaluateAll((cells) => cells.map((c) => ['sun', 'mon', 'tue', 'wed', 'thu', 'fri', 'sat'].find((d) => c.classList.contains(`fc-day-${d}`))));
    expect(days).toEqual(['mon', 'tue', 'wed', 'thu', 'fri']);
    await expect(page.locator('.fc-timeGridWorkWeek-view .fc-timegrid-col[data-date]')).toHaveCount(5);
    await expect(page.getByRole('region', { name: 'Work week calendar' })).toHaveAttribute('tabindex', '0');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  };
  await fiveDays();
  await expect(page.getByRole('button', { name: 'Work week', exact: true })).toHaveClass(/fc-button-active/);

  await page.reload();
  await fiveDays();

  // Week keeps its own name; switching back is remembered too.
  await page.locator('.fc-timeGridWeek-button').click();
  await expect(page.getByRole('region', { name: 'Week calendar' })).toHaveAttribute('tabindex', '0');
  await expect(page.locator('.fc-timeGridWeek-view .fc-col-header-cell')).toHaveCount(7);
  await page.reload();
  await expect(page.locator('.fc-timeGridWeek-view')).toBeVisible();
  await context.close();
});
