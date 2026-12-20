// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Главный сквозной сценарий P1 (обычный режим, snapshot_1.csv → snapshot_2.csv)', () => {
  test('p1-import-snapshot-1-and-queue-tabs', async ({ page }) => {
    // Предусловие: авторизация оператора в обычном режиме на чистой БД.
    await loginAsOperator(page);
    await expect(page).toHaveURL(/\/import$/);

    // 1. Проверить экран /import в обычном режиме.
    await expect(page.locator('input[type="file"]')).toBeAttached();
    await expect(page.getByRole('textbox', { name: 'Дата среза (опционально)' })).toBeVisible();
    const priceUnits = page.getByRole('combobox', { name: 'Единицы цены и баланса' });
    await expect(priceUnits).toBeVisible();
    await expect(priceUnits.locator('option')).toHaveText([
      'Рубли (по умолчанию)',
      'Копейки',
    ]);
    await expect(page.getByRole('button', { name: 'Загрузить и рассчитать' })).toBeVisible();
    const templateLink = page.getByRole('link', { name: 'Скачать шаблон CSV' });
    await expect(templateLink).toBeVisible();
    await expect(templateLink).toHaveAttribute('href', '/demo/template.csv');

    await expect(page.getByRole('button', { name: /Загрузить демо-снимок 1/ })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Сбросить демо' })).toHaveCount(0);
    await expect(page.getByText('Загруженных снимков пока нет')).toBeVisible();

    // 2. Загрузить файл docs/fixtures/snapshot_1.csv с датой среза 2026-12-01.
    const importResponse = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(importResponse.status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toContainText('01.12.2026');
    await expect(importResult).toContainText('Клиентов: 5 (оценено: 4, без оценки: 1)');
    await expect(importResult).toContainText('Новые назначения: рабочая группа — 2, контрольная группа — 1');
    await expect(importResult).toContainText('События за период: продлено — 0, ушло — 0');
    await expect(importResult.getByRole('link', { name: 'Перейти в очередь →' })).toBeVisible();
    await expect(importResult.getByRole('link', { name: 'Открыть отчёт →' })).toBeVisible();
    await expect(page.getByTestId('import-mode-locked')).toBeVisible();

    const historyRow = page
      .getByRole('region', { name: 'История последних прогонов импорта' })
      .locator('tbody tr')
      .first();
    await expect(historyRow).toContainText('CSV');
    await expect(historyRow).toContainText('01.12.2026');
    await expect(historyRow).toContainText('Завершён');
    const historyCells = historyRow.locator('td');
    await expect(historyCells.nth(4)).toHaveText('5');
    await expect(historyCells.nth(5)).toHaveText('4');
    await expect(historyCells.nth(6)).toHaveText('1');

    // 3. Нажать «Перейти в очередь →» для перехода на /queue.
    await importResult.getByRole('link', { name: 'Перейти в очередь →' }).click();
    await expect(page).toHaveURL(/\/queue/);

    await expect(page.locator('main')).toContainText('Разделение: 70/30');
    await expect(page.locator('main')).toContainText('Порог: 0 ₽');
    await expect(page.locator('main')).toContainText('VIP-клиенты: отключён');

    const tabsNav = page.getByRole('navigation', { name: 'Вкладки очереди' });
    await expect(tabsNav.getByRole('link', { name: 'Рабочая очередь 2' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Без оценки 1' })).toBeVisible();

    const queueRows = page
      .getByRole('region', { name: 'Таблица очереди клиентов' })
      .locator('tbody tr');
    await expect(queueRows).toHaveCount(2);

    const row1 = queueRows.nth(0);
    await expect(row1).toContainText('ООО Альфа');
    await expect(row1).toContainText('acc_101');
    await expect(row1).toContainText('Рабочая');
    await expect(row1).toContainText('75 из 100');
    await expect(row1).toContainText('3 750,00 ₽');
    await expect(row1).toContainText('Не отработан');
    await expect(row1.getByRole('link', { name: 'Открыть ООО Альфа' })).toBeVisible();
    await expect(row1.getByRole('button', { name: 'Пропустить ООО Альфа' })).toBeVisible();

    const row2 = queueRows.nth(1);
    await expect(row2).toContainText('Эпсилон');
    await expect(row2).toContainText('acc_105');
    await expect(row2).toContainText('Рабочая');
    await expect(row2).toContainText('74 из 100');
    await expect(row2).toContainText('3 380,00 ₽');
    await expect(row2).toContainText('Не отработан');
    await expect(row2.getByRole('link', { name: 'Открыть Эпсилон' })).toBeVisible();
    await expect(row2.getByRole('button', { name: 'Пропустить Эпсилон' })).toBeVisible();

    // Клиент Гамма (acc_103, риск 28 < 70) не попал в work.
    await expect(page.locator('#queue-table')).not.toContainText('Гамма');
    await expect(page.locator('#queue-table')).not.toContainText('acc_103');

    // 4. Ввести в фильтр «Мин. потери (₽)» значение 3500 и нажать «Применить».
    const minLossInput = page.getByRole('spinbutton', { name: 'Мин. потери (₽)' });
    await minLossInput.fill('3500');
    await page.getByRole('button', { name: 'Применить' }).click();

    await expect(page).toHaveURL(/min_loss=3500/);
    await expect(tabsNav.getByRole('link', { name: 'Рабочая очередь 1' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 0' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Без оценки 1' })).toBeVisible();

    await expect(queueRows).toHaveCount(1);
    await expect(queueRows.first()).toContainText('ООО Альфа');
    await expect(queueRows.first()).toContainText('acc_101');
    await expect(queueRows.first()).toContainText('3 750,00 ₽');
    await expect(page.locator('#queue-table')).not.toContainText('Эпсилон');
    await expect(page.locator('#queue-table')).not.toContainText('acc_105');

    // 5. Вернуть «Мин. потери (₽)» в 0, нажать «Применить», затем перейти на вкладку «Контроль (только чтение)».
    await page.getByRole('spinbutton', { name: 'Мин. потери (₽)' }).fill('0');
    await page.getByRole('button', { name: 'Применить' }).click();
    await expect(tabsNav.getByRole('link', { name: 'Рабочая очередь 2' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' })).toBeVisible();

    await tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' }).click();
    await expect(page).toHaveURL(/tab=control/);

    const controlNotice = page.getByRole('status');
    await expect(controlNotice).toContainText('Контрольная группа защищена от действий');
    await expect(controlNotice).toContainText('только чтение');

    const controlRows = page
      .getByRole('region', { name: 'Таблица очереди клиентов' })
      .locator('tbody tr');
    await expect(controlRows).toHaveCount(1);
    const controlRow = controlRows.first();
    await expect(controlRow).toContainText('ИП Бета');
    await expect(controlRow).toContainText('acc_102');
    await expect(controlRow).toContainText('Контроль');
    await expect(controlRow).toContainText('70 из 100');
    await expect(controlRow).toContainText('1 050,00 ₽');
    await expect(controlRow.getByRole('link', { name: 'Просмотр ИП Бета' })).toBeVisible();
    await expect(controlRow.getByRole('button')).toHaveCount(0);
    await expect(page.locator('#queue-table')).not.toContainText('Гамма');
    await expect(page.locator('#queue-table')).not.toContainText('acc_103');

    // 6. Перейти на вкладку «Без оценки» (tab=no_score).
    await tabsNav.getByRole('link', { name: 'Без оценки 1' }).click();
    await expect(page).toHaveURL(/tab=no_score/);

    const noScoreRows = page
      .getByRole('region', { name: 'Таблица очереди клиентов' })
      .locator('tbody tr');
    await expect(noScoreRows).toHaveCount(1);
    const noScoreRow = noScoreRows.first();
    await expect(noScoreRow).toContainText('Дельта');
    await expect(noScoreRow).toContainText('acc_104');
    await expect(noScoreRow.locator('td').nth(2)).toHaveText('Нет оценки');
    await expect(noScoreRow.locator('td').nth(3)).toHaveText('—');
    await expect(noScoreRow).toContainText('Нет активных или приостановленных услуг');
    await expect(noScoreRow.getByRole('link', { name: 'Просмотр Дельта' })).toBeVisible();
    await expect(page.locator('#queue-table')).not.toContainText('Гамма');
    await expect(page.locator('#queue-table')).not.toContainText('acc_103');
  });
});
