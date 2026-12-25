import { test as base, expect, type BrowserContext, type Page, type Response } from '@playwright/test';
import { spawn, type ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';

export type NoriskMode = 'standard' | 'demo' | 'public_demo';

export const DEFAULT_OPERATOR_NAME = 'Анна Смирнова';
export const DEFAULT_ADMIN_PASSWORD = 'test-secret-pass';

export interface CapturedRequest {
  url: string;
  method: string;
  resourceType: string;
}

export interface RuntimeMonitor {
  pageErrors: string[];
  cspViolations: string[];
  consoleErrors: string[];
  requests: CapturedRequest[];
  attachToContext: (context: BrowserContext) => Promise<void>;
}

interface NoriskFixtures {
  noriskMode: NoriskMode;
  noriskEnv: Record<string, string>;
  noriskTrustServerOrigin: boolean;
  serverUrl: string;
  runtimeMonitor: RuntimeMonitor;
  _autoRuntimeGuards: void;
}

const REPO_ROOT = path.resolve(__dirname, '..');

export function fixturePath(fileName: string): string {
  return path.join(REPO_ROOT, 'docs', 'fixtures', fileName);
}

async function getFreePort(): Promise<number> {
  return await new Promise<number>((resolve, reject) => {
    const server = net.createServer();
    server.unref();
    server.on('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const address = server.address();
      if (!address || typeof address === 'string') {
        server.close(() => reject(new Error('Failed to resolve free TCP port')));
        return;
      }
      const { port } = address;
      server.close((closeErr) => {
        if (closeErr) {
          reject(closeErr);
          return;
        }
        resolve(port);
      });
    });
  });
}

async function waitForHealthz(
  serverUrl: string,
  child: ChildProcess,
  getLogs: () => string,
  timeoutMs = 10_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  let lastError = 'not checked yet';

  while (Date.now() < deadline) {
    if (child.exitCode !== null || child.signalCode !== null) {
      throw new Error(
        `norisk-e2e exited prematurely (code=${child.exitCode}, signal=${child.signalCode}). Logs:\n${getLogs()}`,
      );
    }

    try {
      const res = await fetch(`${serverUrl}/healthz`, {
        signal: AbortSignal.timeout(500),
      });
      const body = (await res.text()).trim();
      if (res.status === 200 && body === 'ok') {
        return;
      }
      lastError = `HTTP ${res.status} body=${JSON.stringify(body)}`;
    } catch (err) {
      lastError = err instanceof Error ? err.message : String(err);
    }

    await new Promise((r) => setTimeout(r, 50));
  }

  throw new Error(
    `Timed out waiting for ${serverUrl}/healthz -> 200 "ok" (last error: ${lastError}). Logs:\n${getLogs()}`,
  );
}

async function stopProcess(child: ChildProcess): Promise<void> {
  if (child.exitCode !== null || child.signalCode !== null) {
    return;
  }

  const exitPromise = new Promise<void>((resolve) => {
    child.once('exit', () => resolve());
    child.once('close', () => resolve());
  });

  child.kill('SIGTERM');

  const exitedGracefully = await Promise.race([
    exitPromise.then(() => true),
    new Promise<boolean>((resolve) => setTimeout(() => resolve(false), 3_000)),
  ]);

  if (!exitedGracefully && child.exitCode === null && child.signalCode === null) {
    child.kill('SIGKILL');
    await exitPromise;
  }
}

function createRuntimeMonitor(): RuntimeMonitor {
  const attachedContexts = new WeakSet<BrowserContext>();
  const attachedPages = new WeakSet<Page>();

  const monitor: RuntimeMonitor = {
    pageErrors: [],
    cspViolations: [],
    consoleErrors: [],
    requests: [],
    async attachToContext(context: BrowserContext): Promise<void> {
      if (attachedContexts.has(context)) {
        return;
      }
      attachedContexts.add(context);

      await context.exposeFunction('__noriskReportCspViolation', (detail: string) => {
        monitor.cspViolations.push(detail);
      });

      await context.addInitScript(() => {
        window.addEventListener('securitypolicyviolation', (event) => {
          const detail = [
            `violatedDirective=${event.violatedDirective}`,
            `effectiveDirective=${event.effectiveDirective}`,
            `blockedURI=${event.blockedURI}`,
            `sourceFile=${event.sourceFile}`,
            `line=${event.lineNumber}`,
          ].join(' ');
          const reporter = (window as unknown as { __noriskReportCspViolation?: (msg: string) => void })
            .__noriskReportCspViolation;
          if (typeof reporter === 'function') {
            reporter(detail);
          }
        });
      });

      const attachPage = (page: Page): void => {
        if (attachedPages.has(page)) {
          return;
        }
        attachedPages.add(page);

        page.on('pageerror', (err) => {
          monitor.pageErrors.push(err.stack || err.message || String(err));
        });

        page.on('console', (msg) => {
          if (msg.type() === 'error') {
            monitor.consoleErrors.push(msg.text());
          }
        });

        page.on('request', (req) => {
          monitor.requests.push({
            url: req.url(),
            method: req.method(),
            resourceType: req.resourceType(),
          });
        });
      };

      for (const existingPage of context.pages()) {
        attachPage(existingPage);
      }
      context.on('page', attachPage);
    },
  };

  return monitor;
}

export const test = base.extend<NoriskFixtures>({
  noriskMode: ['standard', { option: true }],
  noriskEnv: [{}, { option: true }],
  noriskTrustServerOrigin: [false, { option: true }],

  serverUrl: async ({ noriskMode, noriskEnv, noriskTrustServerOrigin }, use) => {
    const binPath = process.env.NORISK_E2E_BIN;
    if (!binPath || !fs.existsSync(binPath)) {
      throw new Error(
        `NORISK_E2E_BIN is not set or missing (${String(binPath)}). Check tests/global-setup.ts.`,
      );
    }

    const port = await getFreePort();
    const serverUrl = `http://127.0.0.1:${port}`;
    const dbDir = fs.mkdtempSync(path.join(os.tmpdir(), 'norisk-e2e-db-'));
    const dbPath = path.join(dbDir, 'norisk.db');

    const env: NodeJS.ProcessEnv = {
      ...process.env,
      NORISK_ADDR: `127.0.0.1:${port}`,
      NORISK_DB_PATH: dbPath,
      NORISK_COOKIE_SECURE: 'false',
      NORISK_CONTROL_PERCENT: '30',
      NORISK_MIN_LOSS_RUB: '0',
      NORISK_VIP_LOSS_RUB: '0',
      NORISK_WINDOW_DAYS: '30',
    };

    if (noriskMode === 'demo') {
      env.NORISK_DEMO_MODE = 'true';
      delete env.NORISK_ADMIN_PASSWORD;
    } else if (noriskMode === 'public_demo') {
      env.NORISK_DEMO_MODE = 'true';
      env.NORISK_PUBLIC_LANDING = 'true';
      env.NORISK_DEMO_AUTOSEED = 'true';
      env.NORISK_DEMO_DESTRUCTIVE_COOLDOWN = '0s';
      delete env.NORISK_ADMIN_PASSWORD;
    } else {
      env.NORISK_DEMO_MODE = 'false';
      env.NORISK_ADMIN_PASSWORD = DEFAULT_ADMIN_PASSWORD;
    }

    for (const [key, value] of Object.entries(noriskEnv)) {
      env[key] = value;
    }
    if (noriskTrustServerOrigin && !env.NORISK_TRUSTED_ORIGINS) {
      env.NORISK_TRUSTED_ORIGINS = serverUrl;
    }

    const logs: string[] = [];
    const child = spawn(binPath, [], {
      cwd: REPO_ROOT,
      env,
      stdio: ['ignore', 'pipe', 'pipe'],
    });

    child.stdout?.on('data', (chunk: Buffer) => logs.push(chunk.toString('utf8')));
    child.stderr?.on('data', (chunk: Buffer) => logs.push(chunk.toString('utf8')));

    try {
      await waitForHealthz(serverUrl, child, () => logs.join(''));
      await use(serverUrl);
    } finally {
      await stopProcess(child);
      fs.rmSync(dbDir, { recursive: true, force: true });
    }
  },

  baseURL: async ({ serverUrl }, use) => {
    await use(serverUrl);
  },

  runtimeMonitor: async ({ context }, use) => {
    const monitor = createRuntimeMonitor();
    await monitor.attachToContext(context);
    await use(monitor);
    expect(monitor.pageErrors, 'Expected strictly 0 unhandled pageerror events').toEqual([]);
    expect(monitor.cspViolations, 'Expected strictly 0 CSP securitypolicyviolation events').toEqual([]);
  },

  _autoRuntimeGuards: [
    async ({ runtimeMonitor }, use) => {
      void runtimeMonitor;
      await use();
    },
    { auto: true },
  ],
});

export { expect };

export async function loginAsOperator(
  page: Page,
  operatorName = DEFAULT_OPERATOR_NAME,
  password = DEFAULT_ADMIN_PASSWORD,
): Promise<void> {
  await page.goto('/login');
  await page.getByRole('textbox', { name: 'Имя оператора' }).fill(operatorName);
  await page.getByRole('textbox', { name: 'Пароль' }).fill(password);
  await page.getByRole('button', { name: 'Войти в панель' }).click();
  await expect(page).not.toHaveURL(/\/login$/);
}

export async function importCsvSnapshot(
  page: Page,
  fileName: string,
  asOf?: string,
): Promise<Response> {
  if (!page.url().endsWith('/import')) {
    await page.goto('/import');
  }
  await page.locator('#csv-file').setInputFiles(fixturePath(fileName));
  if (asOf !== undefined) {
    await page.getByLabel('Дата среза (опционально)').fill(asOf);
  }
  const responsePromise = page.waitForResponse(
    (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
  );
  await page.getByRole('button', { name: 'Загрузить и рассчитать' }).click();
  return await responsePromise;
}
