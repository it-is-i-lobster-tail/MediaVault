import { describe, expect, it } from 'vitest';
import * as fx from '../test/fixtures';
import { indexRows, millis } from './System';

describe('search index rows', () => {
  it('reads both APIs’ times as unix seconds', () => {
    const rows = indexRows(fx.videoSearchIndexes.indexes, fx.audioSearchIndexes.indexes);
    expect(rows.map((r) => `${r.api}:${r.status.index}`)).toEqual(['video:video', 'audio:music', 'audio:audiobooks']);
    expect(rows[0]!.builtAt).toBe(Math.floor(fx.videoSearchIndexes.indexes[0]!.built_at! / 1000));
    expect(rows[1]!.builtAt).toBe(Date.UTC(2026, 11, 1, 10) / 1000);
    expect(rows[2]!.builtAt).toBe(0);
    expect(rows[2]!.lastErrorAt).toBe(Date.UTC(2026, 11, 1, 10, 5) / 1000);
    expect(rows[0]!.lastErrorAt).toBe(0);
  });

  it('formats build durations', () => {
    expect(millis(0)).toBe('0 ms');
    expect(millis(850)).toBe('850 ms');
    expect(millis(4200)).toBe('4.2 s');
  });
});
