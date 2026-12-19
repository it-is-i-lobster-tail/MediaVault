import { execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { writeFileSync } from 'node:fs';
import { join } from 'node:path';

/**
 * With MV_E2E_POSTGRES_URL (a postgres:// URL of a server the suite may
 * create databases on), the server runs on a database of its own, made
 * here and dropped when the run's process exits; without it, SQLite.
 * Returns the server settings for it.
 */
export function database(dir: string): NodeJS.ProcessEnv {
  const admin = process.env.MV_E2E_POSTGRES_URL;
  if (!admin) return {};
  const name = `mv_e2e_${randomBytes(6).toString('hex')}`;
  const psql = (sql: string) => execFileSync('psql', ['-X', '-q', '-v', 'ON_ERROR_STOP=1', '-d', admin, '-c', sql], { stdio: ['ignore', 'ignore', 'inherit'] });
  psql(`CREATE DATABASE ${name}`);
  process.on('exit', () => psql(`DROP DATABASE IF EXISTS ${name} WITH (FORCE)`));
  const u = new URL(admin);
  u.pathname = `/${name}`;
  const file = join(dir, 'postgres-url');
  writeFileSync(file, u.toString(), { mode: 0o600 });
  return { MEDIAVAULT_DATABASE: 'postgres', MEDIAVAULT_POSTGRES_URL_FILE: file };
}
