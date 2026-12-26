// spec: specs/portfolio-risk-map.plan.md
// seed: tests/seed.spec.ts

import path from 'node:path';
import type { Page } from '@playwright/test';
import { test, expect, loginAsOperator } from '../fixtures';

function demoCsvPath(fileName: string): string {
  return path.resolve(__dirname, '../../web/demo', fileName);
}

async function importDemoSnapshot(page: Page, fileName: string, asOf: string): Promise<void> {
  await page.goto('/import');
  await page.locator('#csv-file').setInputFiles(demoCsvPath(fileName));
  await page.getByLabel('Дата среза (опционально)').fill(asOf);
  const resPromise = page.waitForResponse(
    (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
  );
  await page.getByTestId('csv-upload-submit').click();
  expect((await resPromise).status()).toBe(200);
}

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    clientWidth: document.documentElement.clientWidth,
  }));
  expect(
    metrics.scrollWidth,
    `Horizontal overflow on ${page.url()}: scrollWidth=${metrics.scrollWidth} > clientWidth=${metrics.clientWidth}`,
  ).toBeLessThanOrEqual(metrics.clientWidth);
}

function assertZeroRuntimeIssues(runtimeMonitor: {
  pageErrors: string[];
  cspViolations: string[];
  consoleErrors: string[];
  requests: Array<{ url: string }>;
}): void {
  expect(runtimeMonitor.pageErrors, 'Expected strictly 0 unhandled pageerror events').toEqual([]);
  expect(runtimeMonitor.cspViolations, 'Expected strictly 0 CSP violations').toEqual([]);
  expect(runtimeMonitor.consoleErrors, 'Expected strictly 0 console.error entries').toEqual([]);
  const externalRequests = runtimeMonitor.requests.filter((req) => {
    const parsed = new URL(req.url);
    return parsed.hostname !== '127.0.0.1' && parsed.hostname !== 'localhost';
  });
  expect(externalRequests, 'Expected strictly 0 external network requests').toEqual([]);
}

test.describe('Адаптив 390×844: мобильный список карты портфеля и фильтр в очереди', () => {
  test('mobile-390-portfolio-list-navigation-and-reset', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await loginAsOperator(page);
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 1. Открыть /report в окне 390×844.
    await page.goto('/report');
    await expect(page.getByTestId('portfolio-treemap')).not.toBeVisible();

    const mobileList = page.getByTestId('portfolio-mobile-list');
    await expect(mobileList).toBeVisible();
    const items = mobileList.locator('.portfolio-mobile-item');
    await expect(items).toHaveCount(11);
    await expect(mobileList.locator('a.portfolio-mobile-link')).toHaveCount(10);

    const lastItem = items.last();
    await expect(lastItem).toContainText('Прочие тарифы (12)');
    await expect(lastItem.locator('a.portfolio-mobile-link')).toHaveCount(0);

    for (let i = 0; i < 11; i++) {
      await expect(items.nth(i).locator('svg.portfolio-mobile-bar')).toHaveCount(1);
    }

    expect(await page.evaluate(() => document.querySelectorAll('[style]').length)).toBe(0);
    await assertNoHorizontalOverflow(page);

    // 2. Нажать на именную строку мобильного списка 1С-облако Про.
    await mobileList
      .locator('a.portfolio-mobile-link[href*="1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE"]')
      .click();

    await expect(page).toHaveURL(
      /\/queue\?tab=work&plan=1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE\+%D0%9F%D1%80%D0%BE/,
    );
    const planFilter = page.getByTestId('queue-plan-filter');
    await expect(planFilter).toBeVisible();
    await expect(planFilter).toContainText('Тариф: 1С-облако Про');
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(3);
    await assertNoHorizontalOverflow(page);

    // 3. Нажать кнопку сброса queue-plan-reset на 390×844, дождаться GET /queue и завершения settling.
    const resetResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-plan-reset').click();
    expect((await resetResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    expect(new URL(page.url()).searchParams.has('plan')).toBe(false);
    await expect(page.getByTestId('queue-plan-filter')).toHaveCount(0);
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(50);
    await assertNoHorizontalOverflow(page);

    // 4. Проверить CSP и консоль.
    assertZeroRuntimeIssues(runtimeMonitor);
  });
});
