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

test.describe('Карта риска портфеля по тарифам: пустое состояние и День 1', () => {
  test('empty-report-hides-portfolio-risk-map', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);

    // 1. Открыть страницу /report.
    const reportRes = await page.goto('/report');
    expect(reportRes?.status()).toBe(200);
    await expect(
      page.getByRole('heading', {
        name: 'Отчёт: сравнение рабочей и контрольной групп',
        level: 1,
      }),
    ).toBeVisible();
    await expect(page.locator('#report-body')).toContainText(
      'Нет завершённых снимков для расчёта отчёта',
    );
    await expect(page.getByTestId('portfolio-risk-map')).toHaveCount(0);
    await expect(page.getByTestId('portfolio-treemap')).toHaveCount(0);
    await expect(page.getByTestId('portfolio-mobile-list')).toHaveCount(0);

    // 2. Проверить CSP, отсутствие inline-стилей и ошибки среды выполнения.
    expect(await page.evaluate(() => document.querySelectorAll('[style]').length)).toBe(0);
    assertZeroRuntimeIssues(runtimeMonitor);
  });

  test('day-1-portfolio-risk-map-render-and-csp', async ({ page, runtimeMonitor }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await loginAsOperator(page);

    // 1. Перейти на /import, выбрать файл web/demo/snapshot_1.csv, указать дату среза 2026-12-01 и нажать «Загрузить и рассчитать».
    await importDemoSnapshot(page, 'snapshot_1.csv', '2026-12-01');

    // 2. Перейти на /report.
    const reportRes = await page.goto('/report');
    expect(reportRes?.status()).toBe(200);

    const riskMap = page.getByTestId('portfolio-risk-map');
    const summaryRegion = page.getByRole('region', { name: 'Резюме сравнения' });
    await expect(riskMap).toBeVisible();
    await expect(summaryRegion).toBeVisible();

    const riskMapBox = await riskMap.boundingBox();
    const summaryBox = await summaryRegion.boundingBox();
    expect(riskMapBox).not.toBeNull();
    expect(summaryBox).not.toBeNull();
    expect(riskMapBox!.y).toBeLessThan(summaryBox!.y);

    await expect(
      riskMap.getByRole('heading', { name: 'Карта риска портфеля по тарифам', level: 2 }),
    ).toBeVisible();
    await expect(riskMap).toContainText(
      'Площадь — месячная выручка тарифа, цвет — доля выручки под высоким риском (≥ 70)',
    );

    const legend = riskMap.getByLabel('Легенда уровней риска тарифов');
    await expect(legend).toBeVisible();
    await expect(legend).toContainText('< 10 %');
    await expect(legend).toContainText('10–29 %');
    await expect(legend).toContainText('30–59 %');
    await expect(legend).toContainText('≥ 60 %');

    // 3. Проверить геометрию SVG-treemap, состав плиток и <title> подсказки.
    const treemap = page.getByTestId('portfolio-treemap');
    const svg = treemap.locator('svg.portfolio-treemap-svg');
    await expect(svg).toBeVisible();
    await expect(svg).toHaveAttribute('viewBox', '0 0 960 360');

    const tiles = svg.getByTestId('portfolio-tile');
    await expect(tiles).toHaveCount(11);

    for (let i = 0; i < 11; i++) {
      const tileTitle = tiles.nth(i).locator('title');
      await expect(tileTitle).toHaveCount(1);
      const titleText = (await tileTitle.textContent())?.trim() ?? '';
      expect(titleText).toContain('MRR:');
      expect(titleText).toContain('Под риском (≥ 70):');
      expect(titleText).toContain('Ожидаемые потери:');
      expect(titleText).toContain('Клиенты под риском:');
      expect(titleText).toContain('₽');
    }

    const colocationTile = svg.locator('[data-testid="portfolio-tile"][data-plan="Colocation 2U"]');
    await expect(colocationTile).toHaveAttribute('data-risk-level', 'low');
    await expect(colocationTile.locator('title')).toContainText('Colocation 2U');
    await expect(colocationTile.locator('title')).toContainText('147 925,00 ₽');
    await expect(colocationTile.locator('title')).toContainText('(0%)');
    await expect(colocationTile.locator('title')).toContainText('0 из 9');

    const xeonTile = svg.locator('[data-testid="portfolio-tile"][data-plan="Dedicated Xeon E"]');
    await expect(xeonTile).toHaveAttribute('data-risk-level', 'medium');
    await expect(xeonTile.locator('title')).toContainText('Dedicated Xeon E');
    await expect(xeonTile.locator('title')).toContainText('25 000,00 ₽');
    await expect(xeonTile.locator('title')).toContainText('(17%)');
    await expect(xeonTile.locator('title')).toContainText('1 из 11');

    const oneCTile = svg.locator('[data-testid="portfolio-tile"][data-plan="1С-облако Про"]');
    await expect(oneCTile).toHaveAttribute('data-risk-level', 'high');
    await expect(oneCTile.locator('title')).toContainText('1С-облако Про');
    await expect(oneCTile.locator('title')).toContainText('46 020,00 ₽');
    await expect(oneCTile.locator('title')).toContainText('(36%)');
    await expect(oneCTile.locator('title')).toContainText('5 из 14');

    const highLoadTile = svg.locator('[data-testid="portfolio-tile"][data-plan="VPS HighLoad"]');
    await expect(highLoadTile).toHaveAttribute('data-risk-level', 'critical');
    await expect(highLoadTile.locator('title')).toContainText('VPS HighLoad');
    await expect(highLoadTile.locator('title')).toContainText('34 640,00 ₽');
    await expect(highLoadTile.locator('title')).toContainText('(100%)');
    await expect(highLoadTile.locator('title')).toContainText('4 из 4');

    const otherTile = svg.locator('[data-testid="portfolio-tile"][data-plan="Прочие тарифы"]');
    await expect(otherTile).toHaveAttribute('data-risk-level', 'critical');
    await expect(otherTile.locator('title')).toContainText('Прочие тарифы (12 тарифов)');
    await expect(otherTile.locator('title')).toContainText('141 440,00 ₽');
    await expect(otherTile.locator('title')).toContainText('(79%)');
    await expect(otherTile.locator('title')).toContainText('43 из 72');

    // 4. Проверить кликабельность плиток.
    const clickableTiles = svg.locator('a.portfolio-tile-link[data-testid="portfolio-tile"]');
    await expect(clickableTiles).toHaveCount(10);
    for (let i = 0; i < 10; i++) {
      await expect(clickableTiles.nth(i)).toHaveAttribute('href', /^\/queue\?tab=work&plan=/);
    }
    await expect(oneCTile).toHaveAttribute('class', /portfolio-tile-link/);
    await expect(highLoadTile).toHaveAttribute('class', /portfolio-tile-link/);

    const staticOtherTile = svg.locator('g.portfolio-tile-static[data-testid="portfolio-tile"]');
    await expect(staticOtherTile).toHaveCount(1);
    await expect(staticOtherTile).toHaveAttribute('data-plan', 'Прочие тарифы');
    expect(await staticOtherTile.getAttribute('href')).toBeNull();

    // 5. Проверить адаптивность на 1440×900, отсутствие inline-стилей и чистоту браузера.
    await expect(page.getByTestId('portfolio-mobile-list')).not.toBeVisible();
    await expect(treemap).toBeVisible();

    const layoutMetrics = await page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      clientWidth: document.documentElement.clientWidth,
      styleCount: document.querySelectorAll('[style]').length,
    }));
    expect(layoutMetrics.scrollWidth).toBeLessThanOrEqual(layoutMetrics.clientWidth);
    expect(layoutMetrics.styleCount).toBe(0);
    assertZeroRuntimeIssues(runtimeMonitor);
  });
});
