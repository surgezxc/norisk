// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Негативные и защитные сценарии (обычный режим)', () => {
  test('pii-erase-152fz-preserves-report-aggregates', async ({ page }) => {
    // Предусловие: выполнен цикл snapshot_1.csv -> acc_101 contacted с заметкой, acc_105 skipped -> snapshot_2.csv.
    await loginAsOperator(page);
    const snap1Res = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(snap1Res.status()).toBe(200);

    await page.goto('/queue');
    await page.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    const alphaCustomerPath = new URL(page.url()).pathname;

    await page
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Контакт с ООО Альфа по тикету #152');
    const noteResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Отметить contacted с заметкой' }).click();
    expect((await noteResPromise).status()).toBe(200);

    await page.goto('/queue');
    const skipResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить Эпсилон' }).click();
    expect((await skipResPromise).status()).toBe(200);

    const snap2Res = await importCsvSnapshot(page, 'snapshot_2.csv', '2026-12-08');
    expect(snap2Res.status()).toBe(200);

    // 1. Открыть карточку ООО Альфа (acc_101) по запомненному URL (/customers/{id}).
    await page.goto(alphaCustomerPath);
    await expect(page.getByRole('heading', { name: 'ООО Альфа', level: 1 })).toBeVisible();

    // 2. В блоке «152-ФЗ: Обезличить ПДн» ввести неверное подтверждение WRONG и нажать «Обезличить ПДн».
    const confirmInput = page.getByRole('textbox', { name: 'Введите DELETE для подтверждения' });
    const eraseButton = page.getByRole('button', { name: 'Обезличить ПДн' });

    await confirmInput.fill('WRONG');
    const wrongErasePromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === `${alphaCustomerPath}/erase` && res.request().method() === 'POST',
    );
    await eraseButton.click();
    const wrongEraseRes = await wrongErasePromise;
    expect(wrongEraseRes.status()).toBe(400);

    const eraseResult = page.locator('#erase-result');
    await expect(eraseResult).toBeVisible();
    await expect(eraseResult).toHaveText('Для подтверждения обезличивания введите ровно DELETE.');
    await expect(page.getByRole('alert')).toHaveText(
      'Для подтверждения обезличивания введите ровно DELETE.',
    );
    await expect(page.getByRole('heading', { name: 'ООО Альфа', level: 1 })).toBeVisible();

    // 3. Ввести точное подтверждение DELETE и нажать «Обезличить ПДн».
    await confirmInput.fill('DELETE');
    await eraseButton.click();
    await expect(page).toHaveURL(/\/queue\?erased=1$/);

    const erasedStatus = page.getByRole('status');
    await expect(erasedStatus).toContainText('Обезличивание по 152-ФЗ выполнено');
    await expect(erasedStatus).toContainText(
      'Персональные данные клиента обезличены по 152-ФЗ, клиент удалён из очереди, агрегаты отчёта сохранены.',
    );

    const queueWorkRows = page
      .getByRole('region', { name: 'Таблица очереди клиентов' })
      .locator('tbody tr');
    await expect(queueWorkRows).toHaveCount(1);
    await expect(queueWorkRows.first()).toContainText('Эпсилон');
    await expect(queueWorkRows.first()).toContainText('acc_105');
    await expect(page.locator('#queue-table')).not.toContainText('ООО Альфа');
    await expect(page.locator('#queue-table')).not.toContainText('acc_101');

    // Проверить отсутствие обезличенного клиента и в остальных вкладках очереди.
    await page.goto('/queue?tab=control');
    await expect(page.locator('#queue-table')).not.toContainText('ООО Альфа');
    await expect(page.locator('#queue-table')).not.toContainText('acc_101');

    await page.goto('/queue?tab=no_score');
    await expect(page.locator('#queue-table')).not.toContainText('ООО Альфа');
    await expect(page.locator('#queue-table')).not.toContainText('acc_101');

    // 4. Перейти по запомненному прямому URL /customers/{id} обезличенного клиента.
    const erasedPageRes = await page.goto(alphaCustomerPath);
    expect(erasedPageRes?.status()).toBe(404);
    await expect(page.getByRole('heading', { name: 'Клиент не найден', level: 1 })).toBeVisible();
    await expect(page.locator('main')).toContainText('Запрошенный клиент не найден или был обезличен.');

    const { bodyText, docHtml } = await page.evaluate(() => ({
      bodyText: document.body.innerText,
      docHtml: document.documentElement.innerHTML,
    }));
    for (const pii of ['ООО Альфа', 'alpha@example.test', 'acc_101']) {
      expect(bodyText, `Erased 404 page bodyText must not contain ${pii}`).not.toContain(pii);
      expect(docHtml, `Erased 404 page HTML must not contain ${pii}`).not.toContain(pii);
    }

    // 5. Открыть /report (window=30, min_loss=0) — агрегаты полностью сохранены.
    await page.goto('/report?window=30&min_loss=0');
    const mainTable = page.getByRole('region', { name: 'Сравнение рабочей и контрольной групп' });
    await expect(
      mainTable.locator('tbody tr', { hasText: 'Рабочая (work, ITT)' }).locator('td'),
    ).toHaveText(['2', '2', '1', '0', '1', '50.0%', '50.0%', '9 000,00 ₽', '0 (0 усл.)']);

    await expect(
      mainTable.locator('tbody tr', { hasText: 'Контрольная (control)' }).locator('td'),
    ).toHaveText(['1', '1', '0', '1', '0', '0.0%', '0.0%', '0,00 ₽', '0 (0 усл.)']);

    const breakdownTable = page.getByRole('region', {
      name: 'Разбивка рабочей группы по статусу контакта',
    });
    await expect(
      breakdownTable.locator('tbody tr', { hasText: 'Связались (contacted)' }).locator('td'),
    ).toHaveText(['1', '1', '1', '0', '0', '100.0%', '100.0%', '5 000,00 ₽', '0 (0 усл.)']);
  });
});
