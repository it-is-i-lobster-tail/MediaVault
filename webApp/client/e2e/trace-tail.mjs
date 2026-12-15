// Prints the last calls a Playwright trace recorded and which never
// finished: enough to tell what a timed-out test was waiting on when the
// trace itself cannot be opened. Usage: node trace-tail.mjs TRACE.zip
import { execFileSync } from 'node:child_process';

const text = execFileSync('unzip', ['-p', process.argv[2], '*.trace'], { encoding: 'utf8', maxBuffer: 256 << 20 });
const calls = new Map();
for (const line of text.split('\n')) {
  if (!line.startsWith('{')) continue;
  let e;
  try {
    e = JSON.parse(line);
  } catch {
    continue;
  }
  if (e.type === 'before') calls.set(e.callId, { name: e.title ?? `${e.class}.${e.method}`, params: JSON.stringify(e.params ?? {}).slice(0, 160), done: false });
  if (e.type === 'after' && calls.has(e.callId)) {
    const c = calls.get(e.callId);
    c.done = true;
    if (e.error) c.error = String(e.error.message ?? e.error).slice(0, 200);
  }
}
for (const c of [...calls.values()].slice(-25)) {
  console.log(`${c.done ? (c.error ? 'ERR ' : 'ok  ') : 'WAIT'} ${c.name} ${c.params}${c.error ? ` -> ${c.error}` : ''}`);
}
