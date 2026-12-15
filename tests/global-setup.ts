import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

export default async function globalSetup(): Promise<void> {
  const rootDir = path.resolve(__dirname, '..');
  const binDir = fs.mkdtempSync(path.join(os.tmpdir(), 'norisk-e2e-bin-'));
  const binPath = path.join(binDir, 'norisk-e2e');

  execFileSync('go', ['build', '-o', binPath, './cmd/norisk'], {
    cwd: rootDir,
    stdio: 'inherit',
  });

  process.env.NORISK_E2E_BIN = binPath;
  process.env.NORISK_E2E_BIN_DIR = binDir;
}
