// Typed mock data: every object is checked against the generated contract
// types, so a contract change that breaks a screen fails the type-check.
import type { Schemas } from '../api/client';

const now = Math.floor(Date.now() / 1000);
const day = 86400;

export const sessionInfo = {
  authenticated: true,
  csrf_token: 'csrf-token-1',
  session_tag: 'abcd1234abcd1234',
  idle_timeout_seconds: 900,
  absolute_timeout_seconds: 28800,
  idle_expires_at: '2030-01-01T00:15:00Z',
  expires_at: '2030-01-01T08:00:00Z',
  credentials: {
    browser_certificate: {
      not_after: '2030-03-01T00:00:00Z',
      not_before: '2029-12-01T00:00:00Z',
      renewal_due: false,
      expired: false,
      subject: '',
      issuer: 'CN=Neptone console CA',
      names: ['console.neptone.test'],
      key_algorithm: 'ECDSA P-384',
      signature_algorithm: 'ECDSA-SHA384',
    },
    api_certificate: {
      not_after: '2030-01-07T00:00:00Z',
      not_before: '2029-12-31T00:00:00Z',
      renewal_due: false,
      expired: false,
      subject: '',
      issuer: 'CN=Neptone operator root',
      names: ['urn:neptone:console:console'],
      key_algorithm: 'ML-DSA-65',
      signature_algorithm: 'ML-DSA-65',
    },
  },
};

export const status: Schemas['AdminStatus'] = {
  schema: 7,
  backup_age_seconds: 3600,
  certificate_expiry_unix: now + 200 * day,
  issuing_ca_expiry_unix: now + 10 * day + 3600, // an hour of slack so a slow run still reads "10 d"
  state_free_bytes: 50 * 2 ** 30,
  backup_free_bytes: 80 * 2 ** 30,
  denied_requests: 3,
  progress_conflicts: 1,
  stream_write_failures: 0,
  active_streams: 2,
};

export const metrics: Schemas['AdminMetrics'] = {
  uptime_seconds: 7200,
  routes: {
    'GET /v1/me': { count: 10, status: { '2xx': 9, '4xx': 1 }, latency_ms: { sum: 10, max: 3, buckets: {} }, last_unix: now },
    'GET /v1/admin/status': { count: 5, status: { '2xx': 4, '5xx': 1 }, latency_ms: { sum: 5, max: 2, buckets: {} }, last_unix: now },
  },
  counters: { handler_panics: 0 },
};

export const scans: Schemas['AdminScanList'] = {
  scans: [
    { library_id: 'books', media_kind: 'audiobook', root: 'primary', last_generation: 4, accepted_at_ns: (now - 600) * 1e9, files: 120, file_errors: 2, file_error_codes: { malformed_media: 2 }, overflow_files: 0, failure_code: '' },
    { library_id: 'books', media_kind: 'music', root: 'additional', last_generation: 2, accepted_at_ns: (now - 900) * 1e9, files: 40, file_errors: 0, file_error_codes: {}, overflow_files: 0, failure_code: 'manifest_requires_removal_approval' },
    { library_id: 'music', media_kind: 'music', root: 'primary', last_generation: 9, accepted_at_ns: (now - 60) * 1e9, files: 800, file_errors: 0, file_error_codes: {}, overflow_files: 0, failure_code: '' },
  ],
};

export const alice: Schemas['Account'] = { id: 'alice', display_name: 'Alice', role: 'listener', disabled: false, created: now - 30 * day, active_devices: 1, libraries: ['books'] };
export const bob: Schemas['Account'] = { id: 'bob', display_name: 'Bob', role: 'listener', disabled: true, created: now - 20 * day, active_devices: 0, libraries: [] };
export const operator: Schemas['Account'] = { id: 'operator', display_name: 'Operator', role: 'operator', disabled: false, created: now - 90 * day, active_devices: 2, libraries: [] };

export const accounts: Schemas['AccountList'] = { accounts: [alice, bob, operator] };

export const phone: Schemas['AdminDevice'] = {
  id: '0123456789abcdef0123456789abcdef',
  uri: 'urn:neptone:device:alice-phone',
  account_id: 'alice',
  role: 'listener',
  active: true,
  source: 'enrollment',
  not_after: now + 5 * day + 3600,
  last_seen: now - 120,
  created: now - 10 * day,
  renewal_pending: false,
  holdings: { downloads: 3, confirmed_files: 24, confirmed_bytes: 900 * 2 ** 20 },
};
export const oldTablet: Schemas['AdminDevice'] = { ...phone, id: 'fedcba9876543210fedcba9876543210', uri: 'urn:neptone:device:alice-tablet', active: false, not_after: now - day, holdings: null };

export const devices: Schemas['AdminDeviceList'] = { devices: [phone, oldTablet] };

export const enrollments: Schemas['EnrollmentList'] = {
  enrollments: [
    { id: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', account_id: 'alice', device_uri: 'urn:neptone:device:alice-laptop', state: 'pending', created: now - 60, expires_at: now + 540, failures: 0, device_id: null, redeemed_at: null, certificate_not_after: null, created_by: 'operator' },
    { id: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', account_id: 'alice', device_uri: 'urn:neptone:device:alice-phone', state: 'redeemed', created: now - 10 * day, expires_at: now - 10 * day + 600, failures: 0, device_id: phone.id, redeemed_at: now - 10 * day, certificate_not_after: phone.not_after, created_by: 'operator' },
  ],
};

export const created: Schemas['EnrollmentCreated'] = {
  enrollment_id: 'cccccccccccccccccccccccccccccccc',
  account_id: 'alice',
  device_uri: 'urn:neptone:device:alice-watch',
  code: 'abcdefgh234567abcdefgh234567abcdef',
  expires_at: now + 600,
  qr_payload: 'neptone://enroll?v=1&n=localhost&e=localhost:18444&a=localhost:18443&ca=47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU&c=abcdefgh234567abcdefgh234567abcdef&x=1765580400',
  qr: { server_name: 'localhost', enroll_address: 'localhost:18444', api_address: 'localhost:18443', server_ca_sha256: '47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU', code: 'abcdefgh234567abcdefgh234567abcdef', expires_at: now + 600 },
  audit_id: 'dddddddddddddddddddddddddddddddd',
};

export const audit: Schemas['AuditPage'] = {
  entries: [
    { id: 'e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1', actor: 'urn:neptone:console:console', operation: 'account.create', target: 'alice', created_at: '2026-12-01T10:00:00Z', console_session: 'abcd1234abcd1234' },
    { id: 'e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2', actor: 'urn:neptone:console:console', operation: 'device.revoke', target: 'urn:neptone:device:alice-tablet', created_at: '2026-11-30T09:00:00Z', console_session: '' },
  ],
  next_cursor: '',
};

export const podcastStatus: Schemas['PodcastSourceStatusList'] = {
  sources: [{ source_id: 'daily', library_id: 'books', online: true, generation: 3, last_success_unix: now - 3600, blocked_episodes: 1, pending_episodes: 0, library_bytes: 2 ** 30, library_limit_bytes: 10 * 2 ** 30 }],
};

export const podcastRuns: Schemas['PodcastRunList'] = { runs: [{ source_id: 'daily', batch_id: '11112222333344445555666677778888', generation: 3, committed_unix: now - 3600 }] };

export const podcastSources: Schemas['PodcastSourceList'] = {
  sources: [
    { id: 'daily', library_id: 'books', title: 'The Daily', mode: 'public', feed: 'https://example.org/feed.xml', feed_origin: null, media_origins: [], allow_ports: [], managed_by: 'api', created_at: '2026-11-01T00:00:00Z', last_success_at: '2026-12-01T00:00:00Z', generation: 3, show_id: null },
    { id: 'house', library_id: 'books', title: 'House Feed', mode: 'strict', feed: 'https://pub.example/feed', feed_origin: 'pub', media_origins: ['pub'], allow_ports: [], managed_by: 'config', created_at: null, last_success_at: null, generation: 0, show_id: null },
  ],
};

export const libraries: Schemas['AdminLibraryList'] = {
  libraries: [
    {
      id: 'books',
      media: ['audiobook', 'music'],
      scan_history: [{ id: '99999999999999999999999999999999', library_id: 'books', trigger: 'schedule', state: 'accepted', queued_at: '2026-12-01T10:00:00Z', started_at: null, finished_at: null, generation: 4, files: 120, file_errors: 2, failure_code: null }],
      failures: [{ path: 'Author/Book/03.mp3', code: 'probe_failed' }],
      pending_removal: { manifest_digest: 'a'.repeat(64), generation: 3, removed_tracks: 4, removed_items: 1, detected_at: '2026-12-01T10:00:00Z' },
      unmatched_track_count: 1,
    },
  ],
};

export const unmatched: Schemas['UnmatchedTracksPage'] = {
  tracks: [
    {
      track_id: '12121212121212121212121212121212',
      media: 'music',
      path: 'Artist/Album/01 Song.flac',
      title: 'Song (Remaster)',
      artist: 'Artist',
      album: 'Album',
      duration_ms: 200000,
      audio_version: 'b'.repeat(64),
      candidates: [{ track_id: '34343434343434343434343434343434', title: 'Song', artist: 'Artist', album: 'Album', duration_ms: 199000, last_seen_at: '2026-11-01T00:00:00Z', score: 0.92 }],
    },
  ],
  next_cursor: '',
};

export const transcodes: Schemas['AdminTranscodes'] = {
  workers: 2,
  running: 1,
  queued: 3,
  cache: { used_bytes: 5 * 2 ** 30, limit_bytes: 20 * 2 ** 30, entries: 40, pinned_bytes: 2 ** 30, free_bytes: 200 * 2 ** 30, evictions: 7, reconciled: 0 },
  jobs: [{ id: '56565656565656565656565656565656', kind: 'music_track', item_id: '78787878787878787878787878787878', source_version: 'x', profile: '160', reason: 'download', state: 'running', requested_at: '2026-12-01T10:00:00Z', started_at: null, finished_at: null, output_bytes: null, failure_code: null }],
  next_cursor: '',
  encoder: { codec: 'opus-mp4', lossless: 'flac-mp4', version: 'ffmpeg version 9.1', available: true, error: '' },
  live_streams: { active: 1, limit: 4 },
  uncached_original_only: false,
};

export const transcodesOriginalOnly: Schemas['AdminTranscodes'] = {
  ...transcodes,
  running: 0,
  queued: 0,
  jobs: [],
  encoder: { codec: 'opus-caf', lossless: 'flac-mp4', version: 'ffmpeg version 9.1', available: false, error: 'opus-caf self-test encode: ffmpeg: exit status 176' },
};

export const downloads: Schemas['AdminDownloadsPage'] = {
  downloads: [
    { id: '90909090909090909090909090909090', account_id: 'alice', device_id: phone.id, kind: 'album', item_id: 'abababababababababababababababab', profile: '160', state: 'ready', files_total: 10, files_ready: 10, confirmed_files: 8, bytes: 80 * 2 ** 20, created_at: '2026-12-01T10:00:00Z', updated_at: '2026-12-01T11:00:00Z' },
  ],
  next_cursor: '',
};

export const editions: Schemas['EpisodeEditionList'] = {
  editions: [
    { edition_id: 'c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1', codec: 'mp3', duration_ms: 1800000, available: true, current: true },
    { edition_id: 'c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2', codec: 'aac', duration_ms: 1795000, available: true, current: false },
  ],
};

/** GET /me as the console sees it: the operator-role account "console". */
export const consoleDevice: Schemas['AdminDevice'] = {
  id: 'cccccccccccccccccccccccccccccccc',
  uri: 'urn:neptone:console:console',
  account_id: 'console',
  role: 'operator',
  active: true,
  source: 'manual',
  not_after: now + 5 * day,
  last_seen: now,
  created: now - day,
  renewal_pending: false,
  holdings: null,
};

export const me: Schemas['Me'] = {
  account: { id: 'console', display_name: '', role: 'operator' },
  device: { id: consoleDevice.id, uri: consoleDevice.uri, source: 'manual', created: now - day, last_seen: now },
  role: 'operator',
  grants: [],
  certificate: { not_after: now + 5 * day, renew_after: now + 2 * day, renewal_available: false },
  limits: { requests_per_minute: 600, streams_per_device: 4, max_request_body_bytes: 16384 },
  features: ['enrollment'],
  transcoding: null,
};

const hex64 = (c: string) => c.repeat(64);

export const security: Schemas['AdminSecurity'] = {
  generated_at: now,
  certificates: [
    { role: 'server', subject: '', issuer: 'CN=Neptone server root', names: ['neptone.test'], key_algorithm: 'ML-DSA-65', signature_algorithm: 'ML-DSA-65', not_before: now - 30 * day, not_after: now + 200 * day, sha256: hex64('a') },
    { role: 'server_root', subject: 'CN=Neptone server root', issuer: 'CN=Neptone server root', names: [], key_algorithm: 'ML-DSA-65', signature_algorithm: 'ML-DSA-65', not_before: now - 300 * day, not_after: now + 3000 * day, sha256: hex64('b') },
    { role: 'listener_root', subject: 'CN=Neptone listener root', issuer: 'CN=Neptone listener root', names: [], key_algorithm: 'ML-DSA-65', signature_algorithm: 'ML-DSA-65', not_before: now - 300 * day, not_after: now + 3000 * day, sha256: hex64('c') },
    { role: 'operator_root', subject: 'CN=Neptone operator root', issuer: 'CN=Neptone operator root', names: [], key_algorithm: 'ML-DSA-65', signature_algorithm: 'ML-DSA-65', not_before: now - 300 * day, not_after: now + 3000 * day, sha256: hex64('d') },
    // Ten days and an hour: reads "10 d" and is flagged.
    { role: 'issuing', subject: 'CN=Neptone issuing CA', issuer: 'CN=Neptone listener root', names: [], key_algorithm: 'ML-DSA-65', signature_algorithm: 'ML-DSA-65', not_before: now - 80 * day, not_after: now + 10 * day + 3600, sha256: hex64('e') },
  ],
  devices: { active: 4, listener: 2, operator: 1, console: 1, expired: 1, expiring_30d: 1, unknown_expiry: 0, revoked: 3 },
  soonest_expiries: [
    { device_id: '0123456789abcdef0123456789abcdee', account_id: 'bob', uri: 'urn:neptone:device:bob-old', role: 'listener', not_after: now - 2 * day },
    { device_id: '0123456789abcdef0123456789abcdef', account_id: 'alice', uri: 'urn:neptone:device:alice-phone', role: 'listener', not_after: now + 5 * day + 3600 },
  ],
  pending_renewals: [{ device_id: '0123456789abcdef0123456789abcdef', account_id: 'alice', uri: 'urn:neptone:device:alice-phone', issued_at: now - 3600, not_after: now + 90 * day, current_not_after: now + 5 * day }],
  enrollment: {
    enabled: true,
    issuing_loaded: true,
    code_ttl_seconds: 600,
    leaf_validity_days: 90,
    renewal_grace_hours: 24,
    max_failures: 5,
    per_ip_per_minute: 10,
    ip_failure_limit: 20,
    max_connections: 32,
    max_new_connections_per_second: 8,
    per_source_connections: 4,
    per_source_new_connections_per_second: 4,
    open_enrollments: 1,
    locked_enrollments: 1,
    unknown_code_attempts: 7,
  },
  events: [
    { id: 'e'.repeat(32), actor: 'operator', operation: 'refused-self-lockout', target: 'f'.repeat(32), created_at: '2030-01-01T00:00:00Z', console_session: 'abcd1234abcd1234' },
    { id: 'd'.repeat(32), actor: 'enrollment:' + 'a'.repeat(32), operation: 'enrollment-locked', target: 'a'.repeat(32), created_at: '2029-12-31T23:00:00Z', console_session: '' },
    { id: 'c'.repeat(32), actor: 'operator', operation: 'revoke', target: 'b'.repeat(32), created_at: '2029-12-31T22:00:00Z', console_session: '' },
  ],
};

export const system: Schemas['AdminSystem'] = {
  generated_at: now,
  server: { version: '0.3.0', revision: '1773fee0c0de', build_time: '', modified: false, go_version: 'go1.27.5', platform: 'linux/amd64', started_at: '2030-01-01T00:00:00Z', uptime_seconds: 3 * day + 7200 },
  database: {
    schema: 21,
    size_bytes: 48 * 2 ** 20,
    free_bytes: 2 ** 20,
    wal_bytes: 4 * 2 ** 20,
    state_free_bytes: 50 * 2 ** 30,
    migrations: [
      { module: 'core', version: 1, name: 'accounts devices grants audit', applied_at: '2029-01-01T00:00:00Z' },
      { module: 'core', version: 6, name: 'audit paging index and console session', applied_at: '2029-12-01T00:00:00Z' },
      { module: 'music', version: 1, name: 'music catalog', applied_at: '2029-01-01T00:00:00Z' },
    ],
  },
  transcode: {
    enabled: true,
    available: true,
    ffmpeg_version: 'ffmpeg version 8.0 Copyright (c) 2000-2025 the FFmpeg developers',
    codec: 'opus-mp4',
    lossless: 'flac-mp4',
    workers: 2,
    live_streams: 4,
    uncached_original_only: false,
    cache_used_bytes: 9 * 2 ** 30,
    cache_limit_bytes: 10 * 2 ** 30,
    cache_entries: 412,
    cache_free_bytes: 30 * 2 ** 30,
  },
  libraries: [
    { id: 'books', kinds: ['audiobook', 'music'], roots: ['/srv/media/books', '/srv/media/books-music'], counts: [{ kind: 'books', count: 120 }, { kind: 'music_albums', count: 4 }, { kind: 'music_tracks', count: 40 }] },
    { id: 'pods', kinds: [], roots: [], counts: [{ kind: 'podcast_episodes', count: 300 }, { kind: 'podcast_shows', count: 6 }] },
  ],
  backup: { last_backup_at: '2030-01-01T00:00:00Z', age_seconds: 3600, interval_seconds: 3600, free_bytes: 80 * 2 ** 30 },
  config: {
    listen: ':8443',
    server_name: 'neptone.test',
    state_dir: '/var/lib/neptone/state',
    backup_dir: '/var/lib/neptone/backup',
    exchange_dir: '/var/lib/neptone/exchange',
    scratch_dir: '/var/lib/neptone/scratch',
    tls_dir: '/etc/neptone/tls',
    max_connections: 128,
    max_new_connections_per_second: 32,
    enrollment: { listen: ':8444', enroll_address: 'neptone.test:8444', api_address: 'neptone.test:8443' },
    podcasts: { sources: 6, max_bytes: 2 ** 30 },
  },
};
