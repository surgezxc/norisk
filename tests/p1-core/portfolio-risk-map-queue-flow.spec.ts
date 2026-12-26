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

test.describe('Переход по плитке в /queue, сквозное сохранение фильтра и сброс', () => {
  test('tile-click-queue-plan-filter-persistence-and-reset', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 1. Зафиксировать полную очередь Дня 1 (50 строк на первой странице), затем перейти на /report и кликнуть по плитке 1С-облако Про.
    await page.goto('/queue?tab=work');
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(50);

    await page.goto('/report');
    await page.locator('[data-testid="portfolio-tile"][data-plan="1С-облако Про"]').click();

    await expect(page).toHaveURL(
      /\/queue\?tab=work&plan=1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE\+*%D0%9F%D1%80%D0%BE/,
    );
    const planFilter = page.getByTestId('queue-plan-filter');
    await expect(planFilter).toBeVisible();
    await expect(planFilter).toContainText('Тариф: 1С-облако Про');
    await expect(page.getByTestId('queue-plan-reset')).toContainText('×');

    const filteredRows = page.locator('#queue-table tbody tr');
    await expect(filteredRows).toHaveCount(3);
    await expect(page.locator('#queue-table')).toContainText('ООО «Вектор-Мед»');
    await expect(page.locator('#queue-table')).toContainText('АО «УралХимСбыт»');
    await expect(page.locator('#queue-table')).toContainText('ООО «СибЭнергоМонтаж»');

    // 2. Изменить сортировку через queue-sort-select (risk_desc), дождаться GET /queue и завершения settling.
    const sortResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-sort-select').selectOption('risk_desc');
    expect((await sortResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    await expect(page).toHaveURL(/plan=1%D0%A1-/);
    await expect(page).toHaveURL(/sort=risk_desc/);
    await expect(planFilter).toBeVisible();
    await expect(filteredRows).toHaveCount(3);

    // 3. Ввести «Урал» в поиск и нажать кнопку поиска, дождаться GET /queue и завершения settling.
    const searchResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-search-input').fill('Урал');
    await page.getByTestId('queue-search-submit').click();
    expect((await searchResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    await expect(page).toHaveURL(/plan=1%D0%A1-/);
    await expect(page).toHaveURL(/sort=risk_desc/);
    await expect(page).toHaveURL(/q=/);
    await expect(filteredRows).toHaveCount(1);
    await expect(page.locator('#queue-table')).toContainText('АО «УралХимСбыт»');
    await expect(planFilter).toBeVisible();

    // 4. Очистить поиск (сохранив plan и sort=risk_desc), открыть карточку первого клиента и проверить ссылки навигации.
    const clearSearchPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-search-input').fill('');
    await page.getByTestId('queue-search-submit').click();
    expect((await clearSearchPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);
    await expect(filteredRows).toHaveCount(3);

    const firstRowName =
      (await page.locator('#queue-table tbody tr:first-child a.cell-primary').textContent())?.trim() ??
      '';
    const secondRowName =
      (await page.locator('#queue-table tbody tr:nth-child(2) a.cell-primary').textContent())?.trim() ??
      '';
    expect(firstRowName).toBe('ООО «Вектор-Мед»');
    expect(secondRowName).toBe('АО «УралХимСбыт»');

    await page.locator('#queue-table tbody tr:first-child a.cell-primary').click();
    await expect(page).toHaveURL(/\/customers\/\d+\?/);
    await expect(page).toHaveURL(/plan=1%D0%A1-/);
    await expect(page).toHaveURL(/return_to=.*plan%3D1%25D0%25A1-/);

    const nextLink = page.getByTestId('next-in-queue-link');
    await expect(nextLink).toHaveAttribute('href', /plan=1%D0%A1-/);
    await nextLink.click();
    await expect(page).toHaveURL(/\/customers\/\d+\?/);
    await expect(page).toHaveURL(/plan=1%D0%A1-/);
    await expect(page.getByRole('heading', { level: 1 })).toHaveText(secondRowName);

    await page.getByRole('link', { name: 'Вернуться в очередь' }).click();
    await expect(page).toHaveURL(/\/queue\?/);
    await expect(page).toHaveURL(/plan=1%D0%A1-/);
    await expect(planFilter).toBeVisible();

    // 5. Нажать кнопку сброса queue-plan-reset, дождаться GET /queue и завершения HTMX settling.
    const resetResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-plan-reset').click();
    expect((await resetResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    expect(new URL(page.url()).searchParams.has('plan')).toBe(false);
    await expect(page.getByTestId('queue-plan-filter')).toHaveCount(0);
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(50);
    await expect(page.locator('#queue-table')).toContainText('ООО «СеверЛогистик»');

    // 6. Проверить отсутствие CSP-нарушений, ошибок консоли и внешних запросов.
    assertZeroRuntimeIssues(runtimeMonitor);
  });
});
