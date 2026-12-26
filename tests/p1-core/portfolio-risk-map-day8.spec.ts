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

test.describe('Карта риска портфеля по тарифам: обновление на Дне 8', () => {
  test('day-8-portfolio-risk-map-update-and-shared-s-excluded', async ({
    page,
    runtimeMonitor,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);

    // 1. Загрузить снимок Дня 1 (web/demo/snapshot_1.csv, 2026-12-01) и зафиксировать метрики Дня 1 на /report.
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    await page.goto('/report');

    const treemap = page.getByTestId('portfolio-treemap');
    const svg = treemap.locator('svg.portfolio-treemap-svg');
    await expect(svg.getByTestId('portfolio-tile')).toHaveCount(11);

    const day1OneC = svg.locator('[data-testid="portfolio-tile"][data-plan="1С-облако Про"]');
    await expect(day1OneC).toHaveAttribute('data-risk-level', 'high');
    await expect(day1OneC.locator('title')).toContainText('(36%)');
    await expect(day1OneC.locator('title')).toContainText('46 020,00 ₽');

    const day1HighLoad = svg.locator('[data-testid="portfolio-tile"][data-plan="VPS HighLoad"]');
    await expect(day1HighLoad).toHaveAttribute('data-risk-level', 'critical');
    await expect(day1HighLoad.locator('title')).toContainText('(100%)');
    await expect(day1HighLoad.locator('title')).toContainText('34 640,00 ₽');

    const day1Xeon = svg.locator('[data-testid="portfolio-tile"][data-plan="Dedicated Xeon E"]');
    await expect(day1Xeon).toHaveAttribute('data-risk-level', 'medium');
    await expect(day1Xeon.locator('title')).toContainText('(17%)');
    await expect(day1Xeon.locator('title')).toContainText('25 000,00 ₽');

    const day1Other = svg.locator('[data-testid="portfolio-tile"][data-plan="Прочие тарифы"]');
    await expect(day1Other).toHaveAttribute('data-risk-level', 'critical');
    await expect(day1Other.locator('title')).toContainText('(79%)');
    await expect(day1Other.locator('title')).toContainText('141 440,00 ₽');

    // 2. Вернуться на /import и загрузить снимок Дня 8 (web/demo/snapshot_2.csv, 2026-12-08).
    await importDemoSnapshot(page, 'snapshot_2.csv', '2026-12-08');

    // 3. Открыть /report и проверить обновление карты портфеля.
    await page.goto('/report');
    await expect(page.getByTestId('portfolio-risk-map')).toBeVisible();
    await expect(svg).toHaveAttribute('viewBox', '0 0 960 360');
    await expect(svg.getByTestId('portfolio-tile')).toHaveCount(11);

    const day8OneC = svg.locator('[data-testid="portfolio-tile"][data-plan="1С-облако Про"]');
    await expect(day8OneC).toHaveAttribute('data-risk-level', 'low');
    await expect(day8OneC.locator('title')).toContainText('(0%)');
    await expect(day8OneC.locator('title')).toContainText('0,00 ₽');

    const day8HighLoad = svg.locator('[data-testid="portfolio-tile"][data-plan="VPS HighLoad"]');
    await expect(day8HighLoad).toHaveAttribute('data-risk-level', 'low');
    await expect(day8HighLoad.locator('title')).toContainText('(0%)');
    await expect(day8HighLoad.locator('title')).toContainText('0,00 ₽');

    const day8Xeon = svg.locator('[data-testid="portfolio-tile"][data-plan="Dedicated Xeon E"]');
    await expect(day8Xeon).toHaveAttribute('data-risk-level', 'low');
    await expect(day8Xeon.locator('title')).toContainText('(0%)');
    await expect(day8Xeon.locator('title')).toContainText('0,00 ₽');

    const day8Other = svg.locator('[data-testid="portfolio-tile"][data-plan="Прочие тарифы"]');
    await expect(day8Other).toHaveAttribute('data-risk-level', 'low');
    await expect(day8Other.locator('title')).toContainText('(3%)');
    await expect(day8Other.locator('title')).toContainText('4 150,00 ₽');
    await expect(day8Other.locator('title')).toContainText('133 963,33 ₽');

    await expect(
      page.locator('[data-testid="portfolio-tile"][data-plan="Shared S"]'),
    ).toHaveCount(0);

    // 4. Проверить чистоту DOM и отсутствие ошибок браузера.
    expect(await page.evaluate(() => document.querySelectorAll('[style]').length)).toBe(0);
    assertZeroRuntimeIssues(runtimeMonitor);
  });
});
