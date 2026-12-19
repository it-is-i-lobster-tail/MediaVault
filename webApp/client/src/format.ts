const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];

export function bytes(n: number | null | undefined): string {
  if (n === null || n === undefined) return '—';
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

/** "3 d", "5 h", "12 min", "40 s" for a positive number of seconds. */
export function span(seconds: number): string {
  const s = Math.abs(Math.round(seconds));
  if (s >= 2 * 86400) return `${Math.floor(s / 86400)} d`;
  if (s >= 2 * 3600) return `${Math.floor(s / 3600)} h`;
  if (s >= 120) return `${Math.floor(s / 60)} min`;
  return `${s} s`;
}

/** Relative time against now (seconds): "in 3 d" / "5 h ago". */
export function relative(unix: number | null | undefined, now = Date.now() / 1000): string {
  if (!unix) return '—';
  const d = unix - now;
  return d >= 0 ? `in ${span(d)}` : `${span(d)} ago`;
}

export function dateTime(unix: number | null | undefined): string {
  if (!unix) return '—';
  return new Date(unix * 1000).toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');
}

export function isoToUnix(iso: string | null | undefined): number {
  return iso ? Math.floor(Date.parse(iso) / 1000) : 0;
}

/** Countdown "m:ss". */
export function countdown(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

/** The label part of urn:mediavault:<kind>:<label>. */
export function uriLabel(uri: string): string {
  return uri.split(':').pop() ?? uri;
}

/** Days before expiry at which certificates are flagged on the Security page. */
export const CERT_WARN_DAYS = 30;

/** Whole days from now until unix (negative once past). */
export function daysLeft(unix: number, now = Date.now() / 1000): number {
  return Math.floor((unix - now) / 86400);
}

/** ok, warn (within CERT_WARN_DAYS) or bad (expired). */
export function certTone(unix: number, now = Date.now() / 1000): 'ok' | 'warn' | 'bad' {
  if (unix <= now) return 'bad';
  return unix - now < CERT_WARN_DAYS * 86400 ? 'warn' : 'ok';
}

/** "1,234" with the reader's grouping. */
export function count(n: number): string {
  return n.toLocaleString('en-GB');
}

/** Relative time for the unix milliseconds the core and video APIs use. */
export function relativeMs(ms: number | null | undefined): string {
  return relative(ms ? ms / 1000 : 0);
}

export function dateTimeMs(ms: number | null | undefined): string {
  return dateTime(ms ? ms / 1000 : 0);
}

/** A play length, "1 h 5 min" or "3:05", from milliseconds. */
export function playLength(ms: number): string {
  const s = Math.round(ms / 1000);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  return h > 0 ? `${h} h ${m} min` : `${m}:${String(s % 60).padStart(2, '0')}`;
}
