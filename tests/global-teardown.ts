import fs from 'node:fs';

export default async function globalTeardown(): Promise<void> {
  const binDir = process.env.NORISK_E2E_BIN_DIR;
  if (binDir && fs.existsSync(binDir)) {
    fs.rmSync(binDir, { recursive: true, force: true });
  }
}
