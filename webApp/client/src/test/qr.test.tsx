import { render, screen } from '@testing-library/react';
import jsQR from 'jsqr';
import { describe, expect, it } from 'vitest';
import { QrCode } from '../screens/Devices';
import fixtures from './qr-fixtures.json';

interface Fixture {
  text: string;
  version: number;
  rows: string[];
}

/** Rasterises module rows (with a 4-module quiet zone) for jsQR. */
function raster(rows: string[], scale = 4) {
  const n = rows.length + 8;
  const w = n * scale;
  const data = new Uint8ClampedArray(w * w * 4).fill(255);
  rows.forEach((row, y) => {
    for (let x = 0; x < row.length; x++) {
      if (row[x] !== '1') continue;
      for (let dy = 0; dy < scale; dy++)
        for (let dx = 0; dx < scale; dx++) {
          const i = (((y + 4) * scale + dy) * w + (x + 4) * scale + dx) * 4;
          data[i] = data[i + 1] = data[i + 2] = 0;
        }
    }
  });
  return { data, w };
}

describe('Go QR encoder output (fixtures from webApp/server)', () => {
  it.each(fixtures as Fixture[])('an independent decoder reads version $version', (f) => {
    expect(f.rows.length).toBe(17 + 4 * f.version);
    const { data, w } = raster(f.rows);
    const code = jsQR(data, w, w, { inversionAttempts: 'dontInvert' });
    expect(code?.data).toBe(f.text);
    expect(code?.version).toBe(f.version);
  });
});

describe('QrCode', () => {
  it('draws the path as SVG elements with an accessible name', () => {
    render(<QrCode qr={{ version: 1, size: 29, path: 'M4 4h7v1h-7z' }} label="Enrollment QR code" />);
    const img = screen.getByRole('img', { name: 'Enrollment QR code' });
    expect(img.getAttribute('viewBox')).toBe('0 0 29 29');
    expect(img.querySelector('path')?.getAttribute('d')).toBe('M4 4h7v1h-7z');
  });
});
