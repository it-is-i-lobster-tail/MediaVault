import { execFile, execFileSync } from 'node:child_process';
import { accessSync, constants, copyFileSync, mkdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { delimiter, join, resolve } from 'node:path';
import { promisify } from 'node:util';
import { ADMIN_EMAIL, FIXTURE, VIEWERS, sharingFilm, sharingLibrary, sharingOwner, sharingRecipient, viewerEmail } from './lib';

const run = promisify(execFile);

function executable(name: string, env: NodeJS.ProcessEnv): string {
  for (const dir of env.PATH?.split(delimiter) ?? []) {
    const file = resolve(dir, name);
    try {
      accessSync(file, constants.X_OK);
      if (statSync(file).isFile()) return file;
    } catch {
      // Keep looking past missing or inaccessible entries.
    }
  }
  throw new Error(`Browser tests require an executable ${name} on PATH`);
}

/** ffmpeg with lavfi sources only: every byte of the library is synthetic. */
const ffmpeg = (args: string[]) => run('ffmpeg', ['-hide_banner', '-loglevel', 'error', '-y', ...args]);

const srt = `1
00:00:00,000 --> 00:01:50,000
Fixture subtitle line
`;

/** A short H.264 and AAC MP4 a browser plays directly, with a text subtitle when given one. */
async function film(out: string, title: string, seconds: number, subtitles?: string) {
  const subs = subtitles ? ['-i', subtitles] : [];
  const subMap = subtitles ? ['-map', '2:s', '-c:s', 'mov_text', '-metadata:s:s:0', 'language=eng', '-disposition:s:0', 'default'] : [];
  await ffmpeg([
    ...['-f', 'lavfi', '-i', `testsrc2=size=160x90:rate=10:duration=${seconds}`],
    ...['-f', 'lavfi', '-i', `sine=frequency=440:sample_rate=22050:duration=${seconds}`],
    ...subs,
    ...['-map', '0:v', '-map', '1:a', ...subMap],
    ...['-c:v', 'libx264', '-preset', 'ultrafast', '-profile:v', 'baseline', '-pix_fmt', 'yuv420p', '-g', '20'],
    ...['-c:a', 'aac', '-b:a', '32k', '-ac', '1', '-movflags', '+faststart', '-metadata', `title=${title}`, out],
  ]);
}

const picture = (out: string, size: string) => ffmpeg(['-f', 'lavfi', '-i', `testsrc2=size=${size}`, '-frames:v', '1', out]);

/** MP3 tags of an audiobook part. */
const tags = (book: string, part: number, parts: number) => ['-metadata', `album=${book}`, '-metadata', `artist=${FIXTURE.author}`, '-metadata', `title=${book} part ${part}`, '-metadata', `track=${part}/${parts}`];
const mp3 = ['-ac', '1', '-ar', '22050', '-c:a', 'libmp3lame', '-b:a', '32k'];

/**
 * Writes the fixture library under dir/media: films and shows for the
 * video roots, and one audiobook library (with its marker and the indexer's
 * configuration). Returns the server settings that point at them.
 */
async function makeMedia(dir: string): Promise<{ roots: string; audioConfig: string }> {
  const media = join(dir, 'media');
  const films = join(media, 'films');
  const privateRoot = join(media, 'private');
  const privateDir = join(privateRoot, `${sharingFilm} (2003)`);
  mkdirSync(privateDir, { recursive: true });
  const shows = join(media, 'shows');
  const books = join(media, 'books');
  const filmDir = join(films, `${FIXTURE.film} (2001)`);
  const seasonDir = join(shows, `${FIXTURE.show} (2002)`, 'Season 01');
  for (const d of [filmDir, seasonDir, books]) mkdirSync(d, { recursive: true });
  writeFileSync(join(media, 'film.srt'), srt);
  const cover = join(media, 'cover.jpg');

  const bookDir = (title: string) => {
    const d = join(books, title);
    mkdirSync(d, { recursive: true });
    return d;
  };
  const longDir = bookDir(FIXTURE.longBook);
  const twoDir = bookDir(FIXTURE.twoPartBook);
  const shelf = Array.from({ length: FIXTURE.shelf }, (_, i) => `${FIXTURE.shelfBook} ${String(i + 1).padStart(3, '0')}`);
  const shelfDirs = shelf.map(bookDir);

  // A tone long enough that the long playback outlives its test by far: a
  // minute is encoded once and the rest repeated by copying.
  const minute = join(media, 'minute.mp3');
  await Promise.all([
    film(join(privateDir, `${sharingFilm} (2003).mp4`), sharingFilm, 5),
    film(join(filmDir, `${FIXTURE.film} (2001).mp4`), FIXTURE.film, 120, join(media, 'film.srt')),
    film(join(seasonDir, `${FIXTURE.show} - S01E01 - ${FIXTURE.episode}.mp4`), FIXTURE.episode, 120),
    picture(join(filmDir, 'poster.jpg'), '200x300'),
    picture(join(shows, `${FIXTURE.show} (2002)`, 'poster.jpg'), '200x300'),
    picture(cover, '300x300'),
    // A high bit rate, so that the element never holds the whole file
    // and a seek ahead must ask the server again.
    ffmpeg(['-f', 'lavfi', '-i', 'sine=frequency=330:duration=60', '-ac', '2', '-ar', '44100', '-c:a', 'libmp3lame', '-b:a', '256k', minute]),
    // Two short parts, so that a part ends during the test.
    ffmpeg([
      ...['-f', 'lavfi', '-i', 'sine=frequency=550:duration=3'],
      ...['-map', '0', ...mp3, ...tags(FIXTURE.twoPartBook, 1, 2), join(twoDir, '01.mp3')],
      ...['-map', '0', ...mp3, ...tags(FIXTURE.twoPartBook, 2, 2), join(twoDir, '02.mp3')],
    ]),
    // Enough one-second books that the list has a second page: one
    // process, one output per book.
    ffmpeg(['-f', 'lavfi', '-i', 'sine=frequency=660:duration=1', ...shelf.flatMap((t, i) => ['-map', '0', ...mp3, ...tags(t, 1, 1), join(shelfDirs[i]!, '01.mp3')])]),
  ]);
  await ffmpeg(['-stream_loop', '29', '-i', minute, '-c', 'copy', ...tags(FIXTURE.longBook, 1, 1), join(longDir, '01.mp3')]);
  rmSync(minute);
  for (const d of [longDir, twoDir, ...shelfDirs]) copyFileSync(cover, join(d, 'cover.jpg'));

  writeFileSync(join(books, '.mediavault-library'), 'books');
  const audio = join(dir, 'audio');
  for (const d of ['state', 'exchange', 'scratch']) mkdirSync(join(audio, d), { recursive: true });
  const audioConfig = join(audio, 'config.json');
  writeFileSync(
    audioConfig,
    JSON.stringify({
      state_dir: join(audio, 'state'),
      exchange_dir: join(audio, 'exchange'),
      scratch_dir: join(audio, 'scratch'),
      media_roots: { books },
    }),
  );
  return { roots: `films=${films},shows=${shows},private=${privateRoot}`, audioConfig };
}

type Start = (name: string, cmd: string, args: string[], env: NodeJS.ProcessEnv) => () => void;
type Until = (what: string, ok: () => Promise<boolean>, alive: () => void, ms?: number) => Promise<void>;

/**
 * Builds the media worker and the audiobook indexer, writes the fixture
 * library and starts the worker on port. Returns the server's settings
 * for all of it.
 */
export async function startMedia(repo: string, dir: string, bin: string, env: NodeJS.ProcessEnv, start: Start, until: Until, port: number): Promise<NodeJS.ProcessEnv> {
  const ffprobePath = executable('ffprobe', env);
  const ffmpegPath = executable('ffmpeg', env);
  for (const cmd of ['video/cmd/mediavault-media', 'shared/catalog/cmd/mediavault-catalog-indexer']) {
    execFileSync('go', ['build', '-o', bin, `./${cmd}`], { cwd: repo, stdio: 'inherit', env });
  }
  const { roots, audioConfig } = await makeMedia(dir);
  const scratch = join(dir, 'worker-scratch');
  mkdirSync(scratch, { recursive: true });
  const url = `http://127.0.0.1:${port}`;
  const alive = start('worker', join(bin, 'mediavault-media'), [], {
    ...env,
    MEDIAVAULT_MEDIA_LISTEN: `127.0.0.1:${port}`,
    MEDIAVAULT_MEDIA_ROOTS: roots,
    MEDIAVAULT_MEDIA_SCRATCH: scratch,
    // The run's directory is on whatever disk TMPDIR is, not a tmpfs; the
    // media is synthetic, so the worker's test override is enough.
    MEDIAVAULT_MEDIA_SCRATCH_ON_DISK: 'allow',
    MEDIAVAULT_MEDIA_FFMPEG: ffmpegPath,
    MEDIAVAULT_MEDIA_FFPROBE: ffprobePath,
  });
  await until('the media worker', async () => (await fetch(`${url}/healthz`).catch(() => undefined))?.ok === true, alive);
  return { MEDIAVAULT_MEDIA_URL: url, MEDIAVAULT_MEDIA_ROOTS: roots, MEDIAVAULT_AUDIO_CONFIG: audioConfig };
}

async function call(base: string, token: string, method: string, path: string, body?: unknown): Promise<unknown> {
  const r = await fetch(base + path, {
    method,
    headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await r.text();
  // Only the operation and status: answers can hold fixture paths.
  if (!r.ok) throw new Error(`${method} ${path.split('?')[0]}: ${r.status}`);
  return text ? JSON.parse(text) : null;
}

/**
 * Signs the first admin in through the API, makes the media pages' users
 * and the video libraries, scans them, grants the audiobook library
 * and the two common video libraries to the admin and viewers, and waits until
 * both searches find the fixture titles. The admin's session is signed
 * out at the end.
 */
export async function stockLibraries(base: string, mail: string, until: Until, bin: string, env: NodeJS.ProcessEnv): Promise<void> {
  const start = await fetch(`${base}/core/v1/auth/email/start`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ email: ADMIN_EMAIL }) });
  const { request_id } = (await start.json()) as { request_id: string };
  const codeFile = join(mail, 'codes', ADMIN_EMAIL);
  let code = '';
  await until('the admin sign-in code', async () => /^\d+$/.test((code = readCode(codeFile))), () => {});
  rmSync(codeFile, { force: true });
  const verify = await fetch(`${base}/core/v1/auth/email/verify`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ request_id, email: ADMIN_EMAIL, code, device_name: 'e2e setup', device_platform: 'cli' }),
  });
  if (!verify.ok) throw new Error(`email verify: ${verify.status}`);
  const { access_token: token } = (await verify.json()) as { access_token: string };
  const api = (method: string, path: string, body?: unknown) => call(base, token, method, path, body);
  try {
    const me = (await api('GET', '/core/v1/me')) as { id: string };
    const ids = [me.id];
    for (const v of VIEWERS) {
      const u = (await api('POST', '/api/v1/admin/users', { display_name: `Viewer ${v}`, email: viewerEmail(v), is_admin: false })) as { id: string };
      ids.push(u.id);
    }
    const books = (await api('POST', '/core/v1/libraries', { name: 'Books', kind: 'audiobooks', native_folder: { root: 'books', path: '.' } })) as { id: string };
    for (const id of ids.slice(1)) {
      await api('POST', '/core/v1/shares', { resource: { kind: 'library', id: books.id }, grantee: { kind: 'user', user_id: id }, action: 'download' });
    }
    execFileSync(join(bin, 'mediavault-catalog-indexer'), ['-ffprobe', executable('ffprobe', env), '-ffmpeg', executable('ffmpeg', env)], {
      env,
      stdio: ['ignore', 'ignore', 'inherit'],
    });
    const owner = (await api('POST', '/api/v1/admin/users', { ...sharingOwner, is_admin: false })) as { id: string };
    await api('POST', '/api/v1/admin/users', { ...sharingRecipient, is_admin: false });
    for (const [name, kind, root, owner_id] of [
      [FIXTURE.filmLibrary, 'movies', 'films', me.id],
      [FIXTURE.showLibrary, 'shows', 'shows', me.id],
      [sharingLibrary, 'movies', 'private', owner.id],
    ] as const) {
      const lib = (await api('POST', '/api/v1/admin/libraries', { name, kind, owner_id, folders: [{ root, path: '.' }] })) as { id: string };
      // Only the non-admin owner may share the private library.
      for (const id of owner_id === me.id ? ids.slice(1) : []) {
        await api('POST', '/core/v1/shares', { resource: { kind: 'library', id: lib.id }, grantee: { kind: 'user', user_id: id }, action: 'download' });
      }
      const scan = (await api('POST', `/api/v1/admin/libraries/${lib.id}/scans`, { force: false })) as { id: string };
      await until(
        `the scan of ${kind}`,
        async () => {
          const s = (await api('GET', `/api/v1/admin/scans/${scan.id}`)) as { state: string };
          if (s.state === 'failed' || s.state === 'cancelled') throw new Error(`the scan of ${kind} ended ${s.state}`);
          return s.state === 'done';
        },
        () => {},
      );
    }
    // The searches are fed after the writes: wait until they answer, so
    // that no test races the feed.
    const q = encodeURIComponent;
    await until('the video search', async () => ((await api('GET', `/api/v1/search?q=${q(FIXTURE.film)}`)) as { items: unknown[] }).items.length > 0, () => {});
    await until(
      'the audiobook import and search',
      async () => ((await api('GET', `/v1/search?q=${q(FIXTURE.longBook)}&scope=audiobooks`)) as { results: unknown[] }).results.length > 0,
      () => {},
      90_000, // The server checks for manifests once a minute.
    );
  } finally {
    await fetch(`${base}/core/v1/auth/sign-out`, { method: 'POST', headers: { Authorization: `Bearer ${token}` } }).catch(() => undefined);
  }
}

function readCode(file: string): string {
  try {
    return readFileSync(file, 'utf8').trim();
  } catch {
    return '';
  }
}
