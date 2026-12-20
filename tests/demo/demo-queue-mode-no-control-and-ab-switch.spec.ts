// spec: docs/spec.md
// seed: tests/seed.spec.ts

import { test, expect } from '../fixtures';

test.describe('Выбор режима очереди (100/0 без контроля и 70/30 с контролем)', () => {
  test.use({ noriskMode: 'public_demo' });

  test('demo-queue-mode-no-control-and-ab-switch', async ({ page }) => {
    // 1. Открыть лендинг /, выбрать режим «Все в работу (без контроля)» и запустить демо.
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto('/');

    await page.locator('.landing-mode-picker').getByText('Все в работу (без контроля)').click();
    await expect(page.getByTestId('landing-mode-all-work')).toBeChecked();

    const startPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/start' && res.request().method() === 'POST',
    );
    // Верхняя кнопка «Запустить демо» нативно связана с формой #landing-demo-form и передаёт выбранный режим.
    await page.locator('.landing-topbar').getByRole('button', { name: 'Запустить демо' }).click();
    expect((await startPromise).status()).toBe(303);
    await expect(page).toHaveURL(/\/queue$/);

    // 2. Проверить /queue в режиме 100/0: все 74 клиента высокого риска в работе, вкладка и KPI контроля скрыты.
    await expect(page.getByTestId('queue-config-summary')).toContainText('Режим: все в работу (без контроля)');
    await expect(page.getByTestId('tab-control')).toHaveCount(0);
    await expect(page.getByTestId('tab-work')).toContainText('Рабочая очередь');
    await expect(page.getByTestId('tab-work')).toContainText('74');
    await expect(page.locator('.kpi-grid-3 .queue-kpi-card')).toHaveCount(3);
    await expect(page.getByRole('navigation', { name: 'Страницы очереди' })).toContainText(
      'Страница 1 из 2 (всего 74)',
    );

    // Проверить отсутствие горизонтального переполнения на 390px.
    await page.setViewportSize({ width: 390, height: 844 });
    const mobileOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    );
    expect(mobileOverflow).toBe(true);
    await page.setViewportSize({ width: 1440, height: 900 });

    // 3. Перейти на /import, загрузить Демо-снимок 2 (День 8) и проверить /report в режиме без контроля.
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);

    const load2Promise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByTestId('demo-load-step-2').click();
    expect((await load2Promise).status()).toBe(200);

    await page.getByTestId('import-go-report').click();
    await expect(page).toHaveURL(/\/report$/);

    await expect(
      page.getByRole('heading', { name: 'Отчёт по продлениям и удержанию', level: 1 }),
    ).toBeVisible();
    await expect(page.getByTestId('no-control-notice')).toContainText(
      'Включён режим без контрольной группы — все клиенты с высоким риском попадают в работу, сравнение с контролем отключено.',
    );
    await expect(page.getByTestId('low-sample-warning')).toHaveCount(0);
    await expect(page.getByTestId('row-control')).toHaveCount(0);
    await expect(page.locator('.kpi-grid-3 .ant-stat-card')).toHaveCount(3);
    await expect(page.getByTestId('row-work-itt').locator('td')).toHaveText([
      '74',
      '69',
      '44',
      '23',
      '2',
      '63.8%',
      '59.5%',
      '292 880,00 ₽',
      '5 (5 усл.)',
    ]);

    // 4. Вернуться на /import, переключиться обратно на 70/30 и пройти День 1 -> День 8.
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);

    await page.locator('#demo-card').getByText('С контрольной группой (70/30)').click();
    await expect(page.getByTestId('demo-mode-ab')).toBeChecked();

    const load1ABPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByTestId('demo-load-step-1').click();
    expect((await load1ABPromise).status()).toBe(200);
    await expect(page.getByTestId('import-result')).toContainText(
      'Новые назначения: рабочая группа — 52, контрольная группа — 22',
    );

    await page.getByTestId('import-go-queue').click();
    await expect(page).toHaveURL(/\/queue$/);
    await expect(page.getByTestId('queue-config-summary')).toContainText('Разделение: 70/30');
    await expect(page.getByTestId('tab-control')).toContainText('Контрольная группа (только чтение)');
    await expect(page.getByTestId('tab-control')).toContainText('22');

    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    const load2ABPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByTestId('demo-load-step-2').click();
    expect((await load2ABPromise).status()).toBe(200);

    await page.getByTestId('import-go-report').click();
    await expect(page).toHaveURL(/\/report$/);
    await expect(
      page.getByRole('heading', { name: 'Отчёт: сравнение рабочей и контрольной групп', level: 1 }),
    ).toBeVisible();
    await expect(page.getByTestId('low-sample-warning')).toHaveCount(0);
    await expect(page.getByTestId('row-work-itt').locator('td')).toHaveText([
      '52',
      '48',
      '34',
      '12',
      '2',
      '70.8%',
      '65.4%',
      '233 270,00 ₽',
      '4 (4 усл.)',
    ]);
    await expect(page.getByTestId('row-control').locator('td')).toHaveText([
      '22',
      '21',
      '10',
      '11',
      '0',
      '47.6%',
      '45.5%',
      '59 610,00 ₽',
      '1 (1 усл.)',
    ]);

    // 5. На /import переключить режим на «Все в работу (без контроля)» и нажать «Сбросить демо» — сброс применяет выбранный режим.
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);
    await expect(page.locator('#demo-card')).toContainText('Применяется при загрузке снимка 1 или сбросе демо.');

    await page.locator('#demo-card').getByText('Все в работу (без контроля)').click();
    const resetPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/reset' && res.request().method() === 'POST',
    );
    await page.getByTestId('demo-reset').click();
    expect((await resetPromise).status()).toBe(200);
    await expect(page.getByTestId('demo-mode-all-work')).toBeChecked();

    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Очередь' }).click();
    await expect(page.getByTestId('queue-config-summary')).toContainText('Режим: все в работу (без контроля)');
    await expect(page.getByTestId('tab-work')).toContainText('74');
  });
});
