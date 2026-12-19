import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import { chmodSync, createWriteStream, existsSync, mkdirSync, readFileSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { join, resolve } from 'node:path';
import { ADMIN_EMAIL } from './lib';
import { startMedia, stockLibraries } from './media';
import { database } from './postgres';

const repo = resolve(__dirname, '../..');
const client = join(repo, 'webApp/client');

function freePort(): Promise<number> {
  return new Promise((ok, fail) => {
    const s = createServer();
    s.once('error', fail);
    s.listen(0, '127.0.0.1', () => {
      const addr = s.address();
      s.close(() => (addr && typeof addr === 'object' ? ok(addr.port) : fail(new Error('no port'))));
    });
  });
}

async function until(what: string, ok: () => Promise<boolean> | boolean, alive: () => void, ms = 30_000): Promise<void> {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    alive();
    if (await ok()) return;
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`timed out waiting for ${what}`);
}

/**
 * Builds the server and the web app from this checkout, starts the fake
 * SMTP relay and a server on SQLite in the run's temporary directory
 * (MV_E2E_DIR, made by the config) with its first admin, and returns the
 * teardown. Tests find the server through MV_E2E_BASE_URL and the emailed
 * codes through MV_E2E_MAIL_DIR.
 */
export default async function globalSetup(): Promise<() => Promise<void>> {
  const dir = process.env.MV_E2E_DIR;
  if (!dir) throw new Error('MV_E2E_DIR is not set: run the suite through its config (npm run e2e)');
  const children: ChildProcess[] = [];
  // Interrupted, Playwright may not get to the teardown: stop what this
  // started. The config removes the directory and re-raises the signal.
  for (const s of ['SIGINT', 'SIGTERM'] as const) process.once(s, () => children.forEach((c) => c.kill('SIGKILL')));
  const teardown = async () => {
    await Promise.all(
      children.map(
        (c) =>
          new Promise<void>((done) => {
            if (c.exitCode !== null || c.signalCode !== null) return done();
            c.once('exit', () => done());
            c.kill('SIGTERM');
            setTimeout(() => c.kill('SIGKILL'), 10_000).unref();
          }),
      ),
    );
    rmSync(dir, { recursive: true, force: true });
  };
  const start = (name: string, cmd: string, args: string[], env: NodeJS.ProcessEnv) => {
    const log = createWriteStream(join(dir, `${name}.log`));
    const c = spawn(cmd, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
    c.stdout?.pipe(log);
    c.stderr?.pipe(log);
    children.push(c);
    // The tail is kept from the pipes, and the exit is noticed on 'close'
    // (pipes drained), not 'exit': at 'exit' the last output, usually the
    // reason, may not have reached the log file yet.
    let tail = '';
    const keep = (b: Buffer) => (tail = (tail + b.toString()).slice(-4000));
    c.stdout?.on('data', keep);
    c.stderr?.on('data', keep);
    let closed = false;
    c.once('close', () => (closed = true));
    return () => {
      if (closed) throw new Error(`${name} exited (${c.exitCode ?? c.signalCode}):\n${tail}`);
    };
  };

  try {
    // Nothing of the caller's MediaVault settings leaks in: SQLite, no
    // audio configuration, no identity provider.
    const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith('MEDIAVAULT_')));
    const bin = join(dir, 'bin');
    execFileSync('go', ['build', '-o', join(bin, 'mediavault'), './core/cmd/mediavault'], { cwd: repo, stdio: 'inherit', env });
    // The relay of the passkey deployment test: it writes each code to
    // <dir>/codes/<address>.
    execFileSync('go', ['build', '-o', join(bin, 'passkey-tools'), './video/deploy/test/passkey'], { cwd: repo, stdio: 'inherit', env });
    execFileSync('npm', ['run', 'build'], { cwd: client, stdio: 'inherit', env });
    const mediaEnv = await startMedia(repo, dir, bin, env, start, until, await freePort());

    const mail = join(dir, 'mail');
    const relayAlive = start('relay', join(bin, 'passkey-tools'), ['mail', '-dir', mail], env);
    await until('the mail relay', () => existsSync(join(mail, 'smtp-addr')), relayAlive);

    // The key file and the fs object store serve requires, each in its own
    // directory beside the data directory, never inside it.
    const keys = join(dir, 'keys');
    const store = join(dir, 'store');
    for (const d of [keys, store]) {
      mkdirSync(d, { mode: 0o700 });
      chmodSync(d, 0o700);
    }
    const keyFile = join(keys, 'key-file');

    const port = await freePort();
    // localhost, not 127.0.0.1: the passkey relying party needs a host name.
    const base = `http://localhost:${port}`;
    const serverEnv: NodeJS.ProcessEnv = {
      ...env,
      MEDIAVAULT_DATA_DIR: join(dir, 'data'),
      MEDIAVAULT_KEY_FILE: keyFile,
      MEDIAVAULT_STORE: 'fs',
      MEDIAVAULT_STORE_DIR: store,
      MEDIAVAULT_LISTEN: `127.0.0.1:${port}`,
      MEDIAVAULT_PUBLIC_URL: base,
      MEDIAVAULT_WEB_DIR: join(client, 'dist'),
      MEDIAVAULT_SMTP_ADDR: readFileSync(join(mail, 'smtp-addr'), 'utf8').trim(),
      MEDIAVAULT_SMTP_FROM: 'MediaVault <mediavault@example.test>',
      MEDIAVAULT_SMTP_CA_FILE: join(mail, 'smtp-ca.pem'),
      MEDIAVAULT_VIDEO_WATCH: 'off',
      MEDIAVAULT_VIDEO_SCAN_INTERVAL: '0',
      ...mediaEnv,
      ...database(dir),
    };
    execFileSync(join(bin, 'mediavault'), ['keys', 'init', '--out', keyFile], { env: serverEnv, stdio: ['ignore', 'ignore', 'inherit'] });
    chmodSync(keyFile, 0o400);
    execFileSync(join(bin, 'mediavault'), ['user', 'create', '--admin', '--email', ADMIN_EMAIL], { env: serverEnv, stdio: ['ignore', 'ignore', 'inherit'] });
    const serverAlive = start('server', join(bin, 'mediavault'), [], serverEnv);
    await until(
      'the server',
      async () => {
        try {
          return (await fetch(`${base}/core/v1/server`)).ok;
        } catch {
          return false;
        }
      },
      serverAlive,
    );

    await stockLibraries(base, mail, until, bin, { ...env, ...mediaEnv });

    process.env.MV_E2E_BASE_URL = base;
    process.env.MV_E2E_MAIL_DIR = mail;
    return teardown;
  } catch (e) {
    await teardown();
    throw e;
  }
}
