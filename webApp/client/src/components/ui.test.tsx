import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';
import { Confirm, Name, plain } from './ui';

describe('bidi-safe names', () => {
  it('strips embedding and isolate controls for plain contexts', () => {
    const evil = 'ab‮cd⁦ef⁩‪‫‬‭⁧⁨gh';
    expect(plain(evil)).toBe('abcdefgh');
    expect(plain('שלום world')).toBe('שלום world'); // RTL text itself is kept
  });

  it('renders user-supplied names in an isolate', () => {
    render(<Name>{'‮evil'}</Name>);
    const el = screen.getByText('‮evil');
    expect(el.tagName).toBe('BDI');
    expect(el.className).toContain('name');
  });

  it('shows dialog titles and confirm phrases without bidi controls', async () => {
    render(
      <Confirm title={'Disable ‮ecila?'} confirmLabel="Disable" phrase={'al⁦ice'} onConfirm={() => undefined} onCancel={() => undefined}>
        <p>body</p>
      </Confirm>,
    );
    expect(screen.getByRole('alertdialog', { name: 'Disable ecila?' })).toBeTruthy();
    await userEvent.type(screen.getByLabelText(/to confirm/), 'alice');
    expect(screen.getByRole('button', { name: 'Disable' })).toHaveProperty('disabled', false);
  });
});

describe('Confirm', () => {
  function Harness() {
    const [open, setOpen] = useState(false);
    return (
      <div id="app-root">
        <button type="button" onClick={() => setOpen(true)}>
          Open
        </button>
        {open && (
          <Confirm title="Sure?" confirmLabel="Yes" onConfirm={() => setOpen(false)} onCancel={() => setOpen(false)}>
            <p>Really.</p>
          </Confirm>
        )}
      </div>
    );
  }

  it('makes the rest of the page inert while open and restores focus after', async () => {
    render(<Harness />);
    const opener = screen.getByRole('button', { name: 'Open' });
    await userEvent.click(opener);
    const dialog = screen.getByRole('alertdialog', { name: 'Sure?' });
    const app = document.getElementById('app-root')!;
    const appHost = Array.from(document.body.children).find((c) => c.contains(app)) as HTMLElement;
    expect(appHost.inert).toBe(true);
    expect(dialog.closest('.backdrop')!.parentElement).toBe(document.body);
    expect((dialog.closest('.backdrop') as HTMLElement).inert).toBeFalsy();
    expect(dialog.contains(document.activeElement)).toBe(true);
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(appHost.inert).toBe(false);
    expect(document.activeElement).toBe(opener);
  });
});
