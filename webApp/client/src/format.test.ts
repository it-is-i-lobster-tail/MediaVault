import { describe, expect, it } from 'vitest';
import { bytes, countdown, dateTime, relative, span, uriLabel } from './format';

describe('format', () => {
  it('formats sizes, spans and countdowns', () => {
    expect(bytes(512)).toBe('512 B');
    expect(bytes(1536)).toBe('1.5 KiB');
    expect(bytes(null)).toBe('—');
    expect(span(59)).toBe('59 s');
    expect(span(3 * 60)).toBe('3 min');
    expect(span(3 * 3600)).toBe('3 h');
    expect(span(3 * 86400)).toBe('3 d');
    expect(countdown(61)).toBe('1:01');
    expect(countdown(-5)).toBe('0:00');
  });
  it('formats times relative to now', () => {
    expect(relative(1000 + 7200, 1000)).toBe('in 2 h');
    expect(relative(1000 - 300, 1000)).toBe('5 min ago');
    expect(relative(null, 1000)).toBe('—');
    expect(dateTime(0)).toBe('—');
    expect(dateTime(1765580400)).toBe('2025-12-12 23:00:00 UTC');
  });
  it('extracts URI labels', () => {
    expect(uriLabel('urn:mediavault:device:alice-phone')).toBe('alice-phone');
  });
});
