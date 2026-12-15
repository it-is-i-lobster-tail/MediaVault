import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { Podcasts, sourceBody } from './Podcasts';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

describe('Podcasts', () => {
  it('shows diagnostics and runs, and the not-available state for subscriptions', async () => {
    signedIn();
    mockApi();
    render(<Podcasts />);
    expect(await screen.findByText('Not available on this server.')).toBeTruthy();
    const diag = await screen.findByRole('table', { name: 'Podcast source diagnostics' });
    expect(within(diag).getByText('daily')).toBeTruthy();
    expect(within(diag).getByText('1.0 GiB / 10.0 GiB')).toBeTruthy();
    expect(within(screen.getByRole('table', { name: 'Recent podcast import runs' })).getByText('11112222333344445555666677778888')).toBeTruthy();
  });

  it('subscribes a public feed with an idempotency key', async () => {
    signedIn();
    const m = mockApi({ 'GET /api/admin/podcasts/sources': { body: fx.podcastSources }, 'POST /api/admin/podcasts/sources': { status: 201, body: fx.podcastSources.sources[0] } });
    render(<Podcasts />);
    const form = await screen.findByRole('form', { name: 'Subscribe to a podcast' });
    await userEvent.type(within(form).getByLabelText('Source id'), 'daily');
    await userEvent.type(within(form).getByLabelText('Title'), 'The Daily');
    await userEvent.type(within(form).getByLabelText('Feed URL'), 'https://example.org/feed.xml');
    await userEvent.click(within(form).getByRole('button', { name: 'Subscribe' }));
    expect(await screen.findByText('Subscribed to The Daily.')).toBeTruthy();
    const post = m.find('POST', '/api/admin/podcasts/sources')[0]!;
    expect(post.body).toEqual({ id: 'daily', library_id: 'books', title: 'The Daily', mode: 'public', feed: 'https://example.org/feed.xml' });
    expect(post.headers.get('Idempotency-Key')).toMatch(UUID);
  });

  it('asks for strict-mode fields and hides the feed for bundles', async () => {
    signedIn();
    mockApi();
    render(<Podcasts />);
    const form = await screen.findByRole('form', { name: 'Subscribe to a podcast' });
    await userEvent.selectOptions(within(form).getByLabelText('Mode'), 'strict');
    expect(within(form).getByLabelText('Feed origin')).toBeTruthy();
    await userEvent.selectOptions(within(form).getByLabelText('Mode'), 'bundle');
    expect(within(form).queryByLabelText('Feed URL')).toBeNull();
  });

  it('shows the not-available state when subscribing is planned on this server', async () => {
    signedIn();
    mockApi();
    render(<Podcasts />);
    const form = await screen.findByRole('form', { name: 'Subscribe to a podcast' });
    await userEvent.selectOptions(within(form).getByLabelText('Mode'), 'bundle');
    await userEvent.type(within(form).getByLabelText('Source id'), 'offline');
    await userEvent.type(within(form).getByLabelText('Title'), 'Offline');
    await userEvent.click(within(form).getByRole('button', { name: 'Subscribe' }));
    expect(await within(form).findByText(/Subscribing from the console is part of the API contract/)).toBeTruthy();
  });

  it('lists subscriptions and unsubscribes after confirmation; config sources are read-only', async () => {
    signedIn();
    const m = mockApi({ 'GET /api/admin/podcasts/sources': { body: fx.podcastSources }, 'DELETE /api/admin/podcasts/sources/daily': { status: 204 } });
    render(<Podcasts />);
    const table = await screen.findByRole('table', { name: 'Podcast subscriptions' });
    const house = (await within(table).findByText('House Feed')).closest('tr')!;
    expect(within(house).getByText('in configuration')).toBeTruthy();
    const daily = within(table).getByText('The Daily').closest('tr')!;
    await userEvent.click(within(daily).getByRole('button', { name: 'Unsubscribe' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Unsubscribe' }));
    expect(m.find('DELETE', '/api/admin/podcasts/sources/daily')).toHaveLength(1);
  });

  it('looks up editions and approves one', async () => {
    signedIn();
    const id = 'f'.repeat(32);
    const m = mockApi({ [`GET /api/admin/episodes/${id}/editions`]: { body: fx.editions }, [`POST /api/admin/episodes/${id}/edition`]: { body: { episode_id: id, edition_id: 'c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2' } } });
    render(<Podcasts />);
    await userEvent.type(screen.getByLabelText('Episode id'), id);
    await userEvent.click(screen.getByRole('button', { name: 'Show editions' }));
    const table = await screen.findByRole('table', { name: 'Editions of the episode' });
    expect(within(table).getByText('current')).toBeTruthy();
    await userEvent.click(within(table).getByRole('button', { name: 'Make current' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make current' }));
    expect(m.find('POST', `/api/admin/episodes/${id}/edition`)[0]!.body).toEqual({ edition_id: 'c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2' });
  });

  it('builds mode-specific create bodies', () => {
    const base = { id: 'a', library: 'books', title: ' T ', feed: ' https://x/feed ', feedOrigin: 'pub', mediaOrigins: 'pub, cdn ,', ports: '8443, x' };
    expect(sourceBody({ ...base, mode: 'public' })).toEqual({ id: 'a', library_id: 'books', title: 'T', mode: 'public', feed: 'https://x/feed', allow_ports: [8443] });
    expect(sourceBody({ ...base, mode: 'strict' })).toEqual({ id: 'a', library_id: 'books', title: 'T', mode: 'strict', feed: 'https://x/feed', feed_origin: 'pub', media_origins: ['pub', 'cdn'] });
    expect(sourceBody({ ...base, mode: 'bundle' })).toEqual({ id: 'a', library_id: 'books', title: 'T', mode: 'bundle' });
  });
});
