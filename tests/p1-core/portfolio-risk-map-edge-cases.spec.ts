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

test.describe('Краевые и негативные сценарии фильтра по тарифу', () => {
  test('unknown-plan-empty-state-and-reset', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 1. Выполнить прямой переход на /queue?tab=work&plan=НесуществующийТариф.
    const res = await page.goto('/queue?tab=work&plan=НесуществующийТариф');
    expect(res?.status()).toBe(200);

    const emptyState = page.getByTestId('queue-empty');
    await expect(emptyState).toBeVisible();
    await expect(emptyState).toContainText('Нет клиентов по текущему фильтру');

    const planFilter = page.getByTestId('queue-plan-filter');
    await expect(planFilter).toBeVisible();
    await expect(planFilter).toContainText('Тариф: НесуществующийТариф');

    // 2. Нажать кнопку сброса queue-plan-reset, дождаться GET /queue и завершения settling.
    const resetResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-plan-reset').click();
    expect((await resetResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    expect(new URL(page.url()).searchParams.has('plan')).toBe(false);
    await expect(page.getByTestId('queue-plan-filter')).toHaveCount(0);
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(50);

    assertZeroRuntimeIssues(runtimeMonitor);
  });

  test('control-tab-plan-filter-readonly-isolation', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 1. Выполнить прямой переход на /queue?tab=control&plan=1С-облако%20Про.
    const res = await page.goto('/queue?tab=control&plan=1С-облако%20Про');
    expect(res?.status()).toBe(200);

    await expect(page.getByTestId('control-tab-notice')).toContainText(
      'Контрольная группа защищена от действий: только чтение',
    );
    await expect(page.getByTestId('queue-plan-filter')).toContainText('Тариф: 1С-облако Про');

    const rows = page.locator('#queue-table tbody tr');
    await expect(rows).toHaveCount(2);
    await expect(page.locator('#queue-table')).toContainText('ООО «ФинУчёт Онлайн»');
    await expect(page.locator('#queue-table')).toContainText('ООО «РосМеталлГрупп»');

    await expect(
      page.locator('#queue-table tbody button', { hasText: /Пропустить|Отметить контакт/ }),
    ).toHaveCount(0);

    // 2. Перейти в карточку одного из отфильтрованных контрольных клиентов.
    await page.locator('#queue-table tbody tr:first-child a.cell-primary').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await expect(page.locator('main')).toContainText('Контрольная группа — только просмотр');
    await expect(page.getByRole('button', { name: 'Отметить контакт' })).toHaveCount(0);
    await expect(page.getByRole('button', { name: /Пропустить/ })).toHaveCount(0);

    assertZeroRuntimeIssues(runtimeMonitor);
  });

  test('special-chars-plan-plus-decoding', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 1. Выполнить прямой переход на /queue?tab=work&plan=SSL+%2B+DNS+Pro.
    const res = await page.goto('/queue?tab=work&plan=SSL+%2B+DNS+Pro');
    expect(res?.status()).toBe(200);

    await expect(page.getByTestId('queue-plan-filter')).toContainText('Тариф: SSL + DNS Pro');
    await expect(page.getByTestId('queue-empty')).toHaveCount(0);

    const rows = page.locator('#queue-table tbody tr');
    await expect(rows).toHaveCount(8);
    await expect(page.locator('#queue-table')).toContainText('ООО «СмартКофе»');
    await expect(page.locator('#queue-table')).toContainText('АО «БалтМарин»');

    const resetResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
    );
    await page.getByTestId('queue-plan-reset').click();
    expect((await resetResPromise).status()).toBe(200);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    expect(new URL(page.url()).searchParams.has('plan')).toBe(false);
    await expect(page.getByTestId('queue-plan-filter')).toHaveCount(0);
    await expect(rows).toHaveCount(50);

    assertZeroRuntimeIssues(runtimeMonitor);
  });
});
