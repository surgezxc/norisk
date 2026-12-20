// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Негативные и защитные сценарии (обычный режим)', () => {
  test('out-of-order-snapshot-409-rejected', async ({ page }) => {
    // Предусловие: ранее успешно загружен snapshot_1.csv с датой среза 2026-12-01.
    await loginAsOperator(page);
    const firstImport = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(firstImport.status()).toBe(200);

    // 1. Загрузить snapshot_1.csv с более ранней датой среза 2026-11-30.
    const outOfOrderImport = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-11-30');
    expect(outOfOrderImport.status()).toBe(409);

    const alertBox = page.locator('#import-result').getByRole('alert');
    await expect(alertBox).toBeVisible();
    await expect(alertBox).toContainText('Ошибка импорта');
    await expect(alertBox).toContainText(
      'Дата среза снимка раньше последнего завершённого импорта. Данные в базе не изменены — загрузите снимок за текущую или более позднюю дату.',
    );

    // 2. Перейти на /queue — состояние очереди после Снимка 1 полностью сохранено.
    await page.goto('/queue');
    const tabsNav = page.getByRole('navigation', { name: 'Вкладки очереди' });
    await expect(tabsNav.getByRole('link', { name: 'Рабочая очередь 2' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Без оценки 1' })).toBeVisible();

    const table = page.getByRole('region', { name: 'Таблица очереди клиентов' });
    await expect(table).toContainText('ООО Альфа');
    await expect(table).toContainText('acc_101');
    await expect(table).toContainText('Эпсилон');
    await expect(table).toContainText('acc_105');

    await tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' }).click();
    await expect(table).toContainText('ИП Бета');
    await expect(table).toContainText('acc_102');

    await tabsNav.getByRole('link', { name: 'Без оценки 1' }).click();
    await expect(table).toContainText('Дельта');
    await expect(table).toContainText('acc_104');
  });
});
