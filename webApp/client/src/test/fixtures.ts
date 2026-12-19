// Typed mock data: every object is checked against the generated contract
// types, so a contract change that breaks a screen fails the type-check.
import type { Core, Schemas, Video } from '../api/client';

const now = Math.floor(Date.now() / 1000);
const day = 86400;
const nowMs = now * 1000;

export const adminUser: Core['User'] = { id: '11111111-1111-4111-8111-111111111111', display_name: 'Avery Admin', email: 'avery@example.test', is_admin: true, all_libraries: true, may_download: true, created_at: nowMs - 90 * day * 1000 };
export const viewerUser: Core['User'] = { id: '22222222-2222-4222-8222-222222222222', display_name: 'Vic Viewer', is_admin: false, all_libraries: false, may_download: true, created_at: nowMs - 30 * day * 1000 };

export const serverInfo: Core['ServerInfo'] = { name: 'MediaVault', version: '0.1.0', api_version: '1', sign_in: { oidc: true, email: true, passkey: true }, setup_required: false, services: ['video', 'music', 'audiobooks', 'podcasts', 'web'], search: { video: { at: 'core' }, music: { at: 'core' }, audiobooks: { at: 'core' }, podcasts: { at: 'core' } } };

export const device: Core['Device'] = { id: '33333333-3333-4333-8333-333333333333', name: 'Firefox on Linux', platform: 'other', app_version: 'web', created_at: nowMs - day * 1000, last_seen_at: nowMs, current: true, sign_in_method: 'oidc', signed_in: true };

export const adminRow: Video['AdminUser'] = { ...adminUser, disabled: false, library_ids: [], identities: [{ issuer: 'https://id.example.test/realms/home', subject: 'avery' }], updated_at: nowMs };
export const viewerRow: Video['AdminUser'] = { ...viewerUser, email: 'vic@example.test', disabled: false, library_ids: ['44444444-4444-4444-8444-444444444444'], identities: [], updated_at: nowMs };

export const films: Video['AdminLibrary'] = { id: '44444444-4444-4444-8444-444444444444', name: 'Films', owner_id: adminUser.id, owner_name: adminUser.display_name, kind: 'movies', folders: [{ id: '55555555-5555-4555-8555-555555555555', root: 'films', path: '' }], created_at: nowMs, updated_at: nowMs };

export const adminRef: Core['UserRef'] = { id: adminUser.id, display_name: adminUser.display_name };
export const viewerRef: Core['UserRef'] = { id: viewerUser.id, display_name: viewerUser.display_name };

export const filmsLibrary: Core['Library'] = { id: films.id, name: 'Films', kind: 'movies', source_mode: 'vault', owner: adminRef, my_role: 'owner', can_download: true, created_at: nowMs, updated_at: nowMs };
export const recordsLibrary: Core['Library'] = { id: '99999999-9999-4999-8999-999999999999', name: 'Records', kind: 'music', source_mode: 'native', owner: viewerRef, my_role: 'admin', can_download: false, created_at: nowMs, updated_at: nowMs };

export const userShare: Core['Share'] = { id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', library_id: films.id, resource: { kind: 'library', id: films.id }, grantee: { kind: 'user', user_id: viewerUser.id }, action: 'view', expires_at: null, revision: 1, created_by: adminUser.id, created_at: nowMs, updated_at: nowMs };
export const everyoneShare: Core['Share'] = { ...userShare, id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', resource: { kind: 'title', id: 'title-42' }, grantee: { kind: 'everyone' }, action: 'download', expires_at: nowMs + 7 * day * 1000 };

export const videoStatus: Video['ServerStatus'] = {
  version: '0.1.0',
  uptime_ms: 3 * 3600 * 1000,
  schema_version: 1,
  worker: { reachable: true, version: '0.1.0', ffmpeg_version: '8.0' },
  counts: { users: 2, libraries: 1, files: 1234, items: { movie: 300, series: 12, season: 40, episode: 512, video: 0, channel: 0, extra: 9 } },
  running_scans: [],
  downloads: { enabled: true, live_grants: 2, preparing_grants: 0, running_encodes: 1, max_encodes: 2, cache_bytes: 2 ** 30, cache_max_bytes: 8 * 2 ** 30 },
};

export const status: Schemas['AdminStatus'] = { state_free_bytes: 50 * 2 ** 30, denied_requests: 3, progress_conflicts: 1, stream_write_failures: 0, active_streams: 2 };

export const audit: Schemas['AuditPage'] = {
  entries: [
    { id: 'e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1', actor: 'alice', operation: 'grants.replace', target: 'bob', created_at: '2026-12-01T10:00:00Z' },
    { id: 'e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2', actor: 'alice', operation: 'track.link', target: '34343434343434343434343434343434', created_at: '2026-11-30T09:00:00Z' },
  ],
  next_cursor: '',
};


export const metrics: Schemas['AdminMetrics'] = {
  uptime_seconds: 7200,
  routes: {
    'GET /v1/me': { count: 10, status: { '2xx': 9, '4xx': 1 }, latency_ms: { sum: 10, max: 3, buckets: {} }, last_unix: now },
    'GET /v1/admin/status': { count: 5, status: { '2xx': 4, '5xx': 1 }, latency_ms: { sum: 5, max: 2, buckets: {} }, last_unix: now },
  },
  counters: { handler_panics: 0 },
  gauges: { search_music_documents: 4321, search_music_ready: 1 },
};

export const videoSearchIndexes: Video['SearchIndexList'] = {
  indexes: [{ index: 'video', state: 'ready', ready: true, documents: 1500, bytes: 3 * 2 ** 20, applied_seq: 90, newest_seq: 90, lag: 0, gaps: 0, built_at: nowMs - 3600 * 1000, build_duration_ms: 850 }],
};

export const audioSearchIndexes: Schemas['SearchIndexList'] = {
  indexes: [
    { index: 'music', state: 'ready', ready: true, documents: 4321, bytes: 9 * 2 ** 20, applied_seq: 88, newest_seq: 90, lag: 2, gaps: 0, built_at: '2026-12-01T10:00:00Z', build_duration_ms: 4200, last_error: null, last_error_at: null },
    { index: 'audiobooks', state: 'building', ready: false, documents: 0, bytes: 0, applied_seq: 0, newest_seq: 90, lag: 90, gaps: 0, built_at: null, build_duration_ms: 0, last_error: 'search/feed: load audiobooks: database is locked', last_error_at: '2026-12-01T10:05:00Z' },
  ],
};

export const scans: Schemas['AdminScanList'] = {
  scans: [
    { library_id: 'books', media_kind: 'audiobook', root: 'primary', last_generation: 4, accepted_at_ns: (now - 600) * 1e9, files: 120, file_errors: 2, file_error_codes: { malformed_media: 2 }, overflow_files: 0, failure_code: '' },
    { library_id: 'books', media_kind: 'music', root: 'additional', last_generation: 2, accepted_at_ns: (now - 900) * 1e9, files: 40, file_errors: 0, file_error_codes: {}, overflow_files: 0, failure_code: 'manifest_requires_removal_approval' },
    { library_id: 'music', media_kind: 'music', root: 'primary', last_generation: 9, accepted_at_ns: (now - 60) * 1e9, files: 800, file_errors: 0, file_error_codes: {}, overflow_files: 0, failure_code: '' },
  ],
};

export const podcastStatus: Schemas['PodcastSourceStatusList'] = {
  sources: [{ source_id: 'daily', library_id: 'books', online: true, generation: 3, last_success_unix: now - 3600, blocked_episodes: 1, pending_episodes: 0, library_bytes: 2 ** 30, library_limit_bytes: 10 * 2 ** 30 }],
};

export const podcastRuns: Schemas['PodcastRunList'] = { runs: [{ source_id: 'daily', batch_id: '11112222333344445555666677778888', generation: 3, committed_unix: now - 3600 }] };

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
    { id: '90909090909090909090909090909090', account_id: 'alice', device_id: '33333333333333333333333333333333', kind: 'album', item_id: 'abababababababababababababababab', profile: '160', state: 'ready', files_total: 10, files_ready: 10, confirmed_files: 8, bytes: 80 * 2 ** 20, created_at: '2026-12-01T10:00:00Z', updated_at: '2026-12-01T11:00:00Z' },
  ],
  next_cursor: '',
};

export const editions: Schemas['EpisodeEditionList'] = {
  editions: [
    { edition_id: 'c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1', codec: 'mp3', duration_ms: 1800000, available: true, current: true },
    { edition_id: 'c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2', codec: 'aac', duration_ms: 1795000, available: true, current: false },
  ],
};

export const system: Schemas['AdminSystem'] = {
  generated_at: now,
  server: { version: '0.3.0', revision: '1773fee0c0de', build_time: '', modified: false, go_version: 'go1.27.5', platform: 'linux/amd64', started_at: '2030-01-01T00:00:00Z', uptime_seconds: 3 * day + 7200 },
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
  config: {
    state_dir: '/var/lib/mediavault/state',
    exchange_dir: '/var/lib/mediavault/exchange',
    scratch_dir: '/var/lib/mediavault/scratch',
    podcasts: { sources: 6, max_bytes: 2 ** 30 },
  },
};

export const edge: Core['Edge'] = {
  id: '66666666-6666-4666-8666-666666666666',
  name: 'Cabin',
  object_url: 'https://objects.cabin.example.test',
  state: 'active',
  created_at: nowMs - 7 * day * 1000,
  enrolled_at: nowMs - 6 * day * 1000,
  last_seen_at: nowMs - 20 * 1000,
  version: '0.1.0',
  policy_revision: 4,
  applied_revision: 4,
  status: { reported_at: nowMs - 20 * 1000, services: [], placements: [], indexes: [{ index: 'video', state: 'ready', built_at: nowMs - 3600 * 1000, documents: 1500, applied_seq: 90, lag: 0, queries: 3 }], errors: [] },
};

/** The library the edge policy's placement names, as an admin's listLibraries?all=true gives it. */
export const placedLibrary: Core['Library'] = { id: '88888888-8888-4888-8888-888888888888', name: 'Home films', kind: 'movies', source_mode: 'vault', owner: { id: adminUser.id, display_name: adminUser.display_name }, my_role: 'owner', can_download: true, created_at: nowMs, updated_at: nowMs };

export const edgePolicy: Core['EdgePolicy'] = {
  revision: 4,
  services: { video: { mode: 'serve', on_miss: 'fetch', search: 'edge', index: 'placed', index_seq: 2, artwork: 'placed', hot_max_bytes: 100 * 2 ** 30 }, music: { mode: 'pass' }, web: { mode: 'pass' } },
  hot: { max_bytes: 500 * 2 ** 30 },
  cold: { max_bytes: 4e12 },
  placements: [{ id: '77777777-7777-4777-8777-777777777777', service: 'video', scope: 'library', ref_id: '88888888-8888-4888-8888-888888888888', tier: 'cold', objects: 'all' }],
  purge_seq: 3,
};

// Sharing: a library the signed-in user owns, and one seen through a share.
export const ownLibrary: Core['Library'] = { id: '99999999-9999-4999-8999-999999999999', name: 'Home Films', kind: 'movies', source_mode: 'vault', owner: { id: adminUser.id, display_name: adminUser.display_name }, my_role: 'owner', can_download: true, created_at: nowMs, updated_at: nowMs };
export const sharedLibrary: Core['Library'] = { ...ownLibrary, id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', name: 'Their Films', owner: { id: viewerUser.id, display_name: viewerUser.display_name }, my_role: 'viewer', can_download: false };

export const share: Core['Share'] = { id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', library_id: ownLibrary.id, resource: { kind: 'library', id: ownLibrary.id }, grantee: { kind: 'user', user_id: viewerUser.id, user_display_name: viewerUser.display_name }, action: 'view', expires_at: null, revision: 3, created_by: adminUser.id, created_at: nowMs, updated_at: nowMs };

export const recipients: Core['UserRefPage'] = { items: [{ id: viewerUser.id, display_name: viewerUser.display_name }], next_cursor: null };

export const sharedWithMe: Core['SharedWithMeEntry'] = { share_id: share.id, resource: { kind: 'library', id: sharedLibrary.id }, library: { id: sharedLibrary.id, name: sharedLibrary.name, kind: 'movies' }, owner: sharedLibrary.owner, action: 'view', expires_at: null };
