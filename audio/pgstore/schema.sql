-- PostgreSQL 18 baseline. Version rows mirror the logical migrations
-- already present in a freshly initialized SQLite catalog.
CREATE SCHEMA neptone;
REVOKE ALL ON SCHEMA neptone FROM PUBLIC;
SET LOCAL search_path=neptone,pg_catalog;
CREATE COLLATION neptone_unicode (provider=builtin, locale='PG_UNICODE_FAST');
CREATE FUNCTION neptone_fold(text) RETURNS text LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS 'SELECT lower($1 COLLATE neptone.neptone_unicode)';
CREATE FUNCTION search_document(text) RETURNS tsvector LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS $$
 SELECT to_tsvector('simple',regexp_replace(normalize(neptone.neptone_fold($1),NFD),U&'[\0300-\036f]','','g'))
$$;
CREATE FUNCTION count_true(bigint,boolean) RETURNS bigint LANGUAGE SQL IMMUTABLE AS $$
 SELECT $1 + CASE WHEN $2 THEN 1 ELSE 0 END
$$;
CREATE AGGREGATE sum(boolean) (SFUNC=count_true,STYPE=bigint,INITCOND='0');
CREATE FUNCTION hex(bytea) RETURNS text LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS $$SELECT upper(encode($1,'hex'))$$;
CREATE FUNCTION concatenate(text,text) RETURNS text LANGUAGE SQL IMMUTABLE AS $$SELECT concat_ws(',', $1, $2)$$;
CREATE AGGREGATE group_concat(text) (SFUNC=concatenate,STYPE=text);
CREATE FUNCTION separated(text,text,text) RETURNS text LANGUAGE SQL IMMUTABLE AS $$SELECT concat_ws($3,$1,$2)$$;
CREATE AGGREGATE group_concat(text,text) (SFUNC=separated,STYPE=text);
CREATE TABLE schema_migrations(module TEXT NOT NULL,version BIGINT NOT NULL,name TEXT NOT NULL,applied_ns BIGINT NOT NULL,PRIMARY KEY(module,version));
CREATE TABLE accounts(id TEXT PRIMARY KEY, role TEXT NOT NULL CHECK(role IN ('listener','operator')));
CREATE TABLE devices(id TEXT PRIMARY KEY, uri TEXT NOT NULL, fingerprint TEXT NOT NULL, account_id TEXT NOT NULL REFERENCES accounts, active BIGINT NOT NULL DEFAULT 1, UNIQUE(uri,fingerprint));
CREATE UNIQUE INDEX unique_device_fingerprint ON devices(fingerprint);
CREATE TABLE libraries(id TEXT PRIMARY KEY);
CREATE TABLE grants(account_id TEXT REFERENCES accounts,library_id TEXT REFERENCES libraries,PRIMARY KEY(account_id,library_id));
CREATE TABLE scans(library_id TEXT PRIMARY KEY REFERENCES libraries,generation BIGINT NOT NULL,digest TEXT NOT NULL,accepted_ns BIGINT NOT NULL,files BIGINT NOT NULL,errors BIGINT NOT NULL, media_kind TEXT NOT NULL DEFAULT 'audiobook' CHECK(media_kind IN ('audiobook','music')));
CREATE TABLE audit(id TEXT PRIMARY KEY,actor TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,created BIGINT NOT NULL, session TEXT NOT NULL DEFAULT '');
CREATE TABLE removal_approvals(library_id TEXT PRIMARY KEY REFERENCES libraries,digest TEXT NOT NULL);
CREATE TABLE account_profiles(account_id TEXT PRIMARY KEY REFERENCES accounts, display_name TEXT NOT NULL DEFAULT '', disabled BIGINT NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)), created BIGINT NOT NULL DEFAULT 0);
CREATE TABLE device_state(device_id TEXT PRIMARY KEY REFERENCES devices, created BIGINT NOT NULL DEFAULT 0, last_seen BIGINT, not_after BIGINT, source TEXT NOT NULL DEFAULT 'manual' CHECK(source IN ('manual','enrollment')), next_fingerprint TEXT UNIQUE, next_created BIGINT, next_not_after BIGINT, next_chain_pem TEXT);
CREATE TABLE enrollments(id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts, device_uri TEXT NOT NULL, selector TEXT NOT NULL UNIQUE, code_hash TEXT NOT NULL, created BIGINT NOT NULL, expires BIGINT NOT NULL, created_by TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','redeemed','cancelled','locked')), failures BIGINT NOT NULL DEFAULT 0,
 device_id TEXT REFERENCES devices, fingerprint TEXT, chain_pem TEXT, not_after BIGINT, redeemed BIGINT);
CREATE INDEX enrollments_account ON enrollments(account_id);
CREATE TABLE idempotency(account_id TEXT NOT NULL REFERENCES accounts,key TEXT NOT NULL,fingerprint TEXT NOT NULL,status BIGINT NOT NULL,etag TEXT NOT NULL,location TEXT NOT NULL,content_type TEXT NOT NULL,body BYTEA NOT NULL,created_ns BIGINT NOT NULL,PRIMARY KEY(account_id,key));
CREATE INDEX idempotency_by_age ON idempotency(created_ns);
CREATE TABLE enrollment_misses(id BIGINT PRIMARY KEY CHECK(id=1), n BIGINT NOT NULL DEFAULT 0);
CREATE INDEX audit_by_time ON audit(created DESC, id DESC);
CREATE TABLE retired_keys(fingerprint TEXT PRIMARY KEY, device_id TEXT NOT NULL, retired BIGINT NOT NULL);
CREATE TABLE server_keys(name TEXT PRIMARY KEY,key BYTEA NOT NULL,created_ns BIGINT NOT NULL);
CREATE TABLE creation_keys(account_id TEXT NOT NULL REFERENCES accounts,key TEXT NOT NULL,fingerprint TEXT NOT NULL,module TEXT NOT NULL,object_id TEXT NOT NULL,PRIMARY KEY(account_id,key));
CREATE TABLE books(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,title TEXT NOT NULL,author TEXT NOT NULL,narrator TEXT NOT NULL,series TEXT NOT NULL,available BIGINT NOT NULL DEFAULT 1, artwork TEXT NOT NULL DEFAULT '', added_ns BIGINT NOT NULL DEFAULT 0);
CREATE INDEX books_by_library ON books(library_id,id);
CREATE TABLE tracks(id TEXT PRIMARY KEY,book_id TEXT NOT NULL REFERENCES books,path TEXT NOT NULL,digest TEXT NOT NULL,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,duration_ms BIGINT NOT NULL,codec TEXT NOT NULL,ordinal BIGINT NOT NULL,chapters BYTEA NOT NULL,available BIGINT NOT NULL DEFAULT 1);
CREATE INDEX tracks_by_book ON tracks(book_id,ordinal);
CREATE TABLE progress(account_id TEXT REFERENCES accounts,book_id TEXT REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms BIGINT NOT NULL,media_revision TEXT NOT NULL,completed BIGINT NOT NULL,revision TEXT NOT NULL,updated BIGINT NOT NULL,PRIMARY KEY(account_id,book_id));
CREATE TABLE bookmarks(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts,book_id TEXT NOT NULL REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms BIGINT NOT NULL,media_revision TEXT NOT NULL,label TEXT NOT NULL, created_seq BIGINT NOT NULL DEFAULT 0);
CREATE INDEX books_by_artwork ON books(artwork) WHERE artwork<>'';
CREATE INDEX books_by_added ON books(library_id,added_ns);
CREATE INDEX progress_by_account ON progress(account_id,updated);
CREATE INDEX bookmarks_by_account ON bookmarks(account_id,book_id);
CREATE TABLE book_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns BIGINT NOT NULL);
CREATE INDEX book_changes_by_key ON book_changes(library_id,account_id,kind,item_id);
CREATE INDEX book_changes_by_time ON book_changes(at_ns);
CREATE TABLE book_changes_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
CREATE TABLE book_scans(library_id TEXT PRIMARY KEY,overflow BIGINT NOT NULL,error_codes TEXT NOT NULL);
CREATE TABLE podcast_shows(id TEXT PRIMARY KEY, source TEXT NOT NULL UNIQUE, library TEXT NOT NULL REFERENCES libraries, title TEXT NOT NULL, publisher TEXT NOT NULL, generation BIGINT NOT NULL DEFAULT 0, refreshed BIGINT NOT NULL DEFAULT 0, artwork TEXT NOT NULL DEFAULT '');
CREATE TABLE podcast_episodes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,id TEXT NOT NULL UNIQUE,show_id TEXT NOT NULL REFERENCES podcast_shows, source_key TEXT NOT NULL, title TEXT NOT NULL, notes TEXT NOT NULL,published TEXT NOT NULL,seen_generation BIGINT NOT NULL,status TEXT NOT NULL,current_edition TEXT, artwork TEXT NOT NULL DEFAULT '', added_ns BIGINT NOT NULL DEFAULT 0, UNIQUE(show_id,source_key));
CREATE INDEX podcast_episodes_show ON podcast_episodes(show_id,seq);
CREATE TABLE podcast_blobs(library TEXT REFERENCES libraries,digest TEXT,size BIGINT NOT NULL,mtime BIGINT NOT NULL,present BIGINT NOT NULL,PRIMARY KEY(library,digest));
CREATE TABLE podcast_editions(id TEXT PRIMARY KEY,episode TEXT NOT NULL REFERENCES podcast_episodes(id),digest TEXT NOT NULL,codec TEXT NOT NULL,duration BIGINT NOT NULL,UNIQUE(episode,digest));
CREATE INDEX podcast_editions_blob ON podcast_editions(digest);
CREATE TABLE podcast_receipts(source TEXT NOT NULL,batch TEXT NOT NULL,generation BIGINT NOT NULL,report_digest TEXT NOT NULL,committed BIGINT NOT NULL,PRIMARY KEY(source,batch));
CREATE TABLE podcast_reservation_uses(source TEXT NOT NULL,reservation TEXT NOT NULL,PRIMARY KEY(source,reservation));
CREATE TABLE podcast_follows(account TEXT REFERENCES accounts,show_id TEXT REFERENCES podcast_shows,after_seq BIGINT NOT NULL,PRIMARY KEY(account,show_id));
CREATE TABLE podcast_states(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),read BIGINT NOT NULL DEFAULT 0,pin BIGINT NOT NULL DEFAULT 0,played BIGINT NOT NULL DEFAULT 0,played_at BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(account,episode));
CREATE TABLE podcast_progress(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position BIGINT NOT NULL,completed BIGINT NOT NULL,revision TEXT NOT NULL,updated BIGINT NOT NULL,PRIMARY KEY(account,episode));
CREATE TABLE podcast_queue(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),ordinal BIGINT NOT NULL,PRIMARY KEY(account,episode),UNIQUE(account,ordinal));
CREATE TABLE podcast_queue_revisions(account TEXT PRIMARY KEY REFERENCES accounts,revision TEXT NOT NULL, updated BIGINT NOT NULL DEFAULT 0);
CREATE TABLE podcast_bookmarks(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES accounts,episode TEXT NOT NULL REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position BIGINT NOT NULL,label TEXT NOT NULL, created_seq BIGINT NOT NULL DEFAULT 0);
CREATE INDEX podcast_shows_artwork ON podcast_shows(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_artwork ON podcast_episodes(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_added ON podcast_episodes(added_ns);
CREATE INDEX podcast_progress_account ON podcast_progress(account,updated);
CREATE TABLE podcast_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns BIGINT NOT NULL);
CREATE INDEX podcast_changes_by_key ON podcast_changes(library_id,account_id,kind,item_id);
CREATE INDEX podcast_changes_by_account ON podcast_changes(account_id,kind,item_id);
CREATE INDEX podcast_changes_by_time ON podcast_changes(at_ns);
CREATE TABLE podcast_changes_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
CREATE TABLE music_scans(library_id TEXT PRIMARY KEY REFERENCES libraries,generation BIGINT NOT NULL,digest TEXT NOT NULL,accepted_ns BIGINT NOT NULL,files BIGINT NOT NULL,errors BIGINT NOT NULL, overflow BIGINT NOT NULL DEFAULT 0, error_codes TEXT NOT NULL DEFAULT '{}', unapproved_removed BIGINT NOT NULL DEFAULT 0, peak_tracks BIGINT NOT NULL DEFAULT 0);
CREATE TABLE music_artists(id TEXT PRIMARY KEY,name TEXT NOT NULL,sort_name TEXT NOT NULL,mbid TEXT NOT NULL,added_ns BIGINT NOT NULL,shuffle BIGINT NOT NULL);
CREATE TABLE music_albums(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,
 compilation BIGINT NOT NULL,year BIGINT NOT NULL,original_year BIGINT NOT NULL,mb_release TEXT NOT NULL,mb_release_group TEXT NOT NULL,rg_gain DOUBLE PRECISION,rg_peak DOUBLE PRECISION,artwork TEXT NOT NULL,
 disc_count BIGINT NOT NULL,track_count BIGINT NOT NULL,duration_ms BIGINT NOT NULL,added_ns BIGINT NOT NULL,available BIGINT NOT NULL,shuffle BIGINT NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_albums_by_library ON music_albums(library_id,available);
CREATE INDEX music_albums_by_artist ON music_albums(artist_id);
CREATE TABLE music_tracks(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,album_id TEXT NOT NULL REFERENCES music_albums,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_sort TEXT NOT NULL,
 disc BIGINT NOT NULL,number BIGINT NOT NULL,year BIGINT NOT NULL,compilation BIGINT NOT NULL,mb_recording TEXT NOT NULL,mb_track TEXT NOT NULL,mb_release TEXT NOT NULL,mb_artists TEXT NOT NULL,
 rg_track_gain DOUBLE PRECISION,rg_track_peak DOUBLE PRECISION,rg_album_gain DOUBLE PRECISION,rg_album_peak DOUBLE PRECISION,artwork TEXT NOT NULL,
 version TEXT NOT NULL,path TEXT NOT NULL,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps BIGINT NOT NULL,sample_rate BIGINT NOT NULL,
 bit_depth BIGINT NOT NULL,channels BIGINT NOT NULL,lossless BIGINT NOT NULL,duration_ms BIGINT NOT NULL,
 added_ns BIGINT NOT NULL,available BIGINT NOT NULL,vanished_ns BIGINT NOT NULL,unmatched BIGINT NOT NULL,shuffle BIGINT NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_tracks_by_library ON music_tracks(library_id,available);
CREATE INDEX music_tracks_by_album ON music_tracks(album_id,disc,number);
CREATE INDEX music_tracks_by_recording ON music_tracks(library_id,mb_recording);
CREATE TABLE music_files(library_id TEXT NOT NULL REFERENCES libraries,path TEXT NOT NULL,digest TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,
 codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps BIGINT NOT NULL,sample_rate BIGINT NOT NULL,bit_depth BIGINT NOT NULL,channels BIGINT NOT NULL,lossless BIGINT NOT NULL,duration_ms BIGINT NOT NULL,
 PRIMARY KEY(library_id,path));
CREATE INDEX music_files_by_track ON music_files(track_id);
CREATE TABLE music_track_artists(track_id TEXT NOT NULL REFERENCES music_tracks,ordinal BIGINT NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,PRIMARY KEY(track_id,ordinal));
CREATE INDEX music_track_artists_by_artist ON music_track_artists(artist_id);
CREATE TABLE music_genres(id TEXT PRIMARY KEY,name TEXT NOT NULL);
CREATE TABLE music_track_genres(track_id TEXT NOT NULL REFERENCES music_tracks,genre_id TEXT NOT NULL REFERENCES music_genres,PRIMARY KEY(track_id,genre_id));
CREATE INDEX music_track_genres_by_genre ON music_track_genres(genre_id);
CREATE TABLE music_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,generation BIGINT NOT NULL,at_ns BIGINT NOT NULL, account_id TEXT NOT NULL DEFAULT '');
CREATE INDEX music_changes_by_library ON music_changes(library_id,seq);
CREATE TABLE music_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
CREATE TABLE music_playlists(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts,name TEXT NOT NULL,description TEXT NOT NULL,revision TEXT NOT NULL,created_ns BIGINT NOT NULL,updated_ns BIGINT NOT NULL);
CREATE INDEX music_playlists_by_account ON music_playlists(account_id);
CREATE TABLE music_playlist_entries(id TEXT PRIMARY KEY,playlist_id TEXT NOT NULL REFERENCES music_playlists ON DELETE CASCADE,ordinal BIGINT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,added_ns BIGINT NOT NULL);
CREATE INDEX music_playlist_entries_by_playlist ON music_playlist_entries(playlist_id,ordinal);
CREATE INDEX music_playlist_entries_by_track ON music_playlist_entries(track_id);
CREATE TABLE music_favourites(account_id TEXT NOT NULL REFERENCES accounts,kind TEXT NOT NULL CHECK(kind IN ('artist','album','music_track')),item_id TEXT NOT NULL,created_ns BIGINT NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE INDEX music_favourites_recent ON music_favourites(account_id,created_ns);
CREATE TABLE music_ratings(account_id TEXT NOT NULL REFERENCES accounts,kind TEXT NOT NULL CHECK(kind IN ('album','music_track')),item_id TEXT NOT NULL,rating BIGINT NOT NULL CHECK(rating BETWEEN 1 AND 5),updated_ns BIGINT NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE TABLE music_queues(account_id TEXT PRIMARY KEY REFERENCES accounts,revision TEXT NOT NULL,state TEXT NOT NULL,updated_ns BIGINT NOT NULL,device_id TEXT NOT NULL);
CREATE TABLE music_plays(account_id TEXT NOT NULL REFERENCES accounts,play_id TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,started_ns BIGINT NOT NULL,played_ms BIGINT NOT NULL,completed BIGINT NOT NULL,fingerprint TEXT NOT NULL,received_ns BIGINT NOT NULL,PRIMARY KEY(account_id,play_id));
CREATE INDEX music_plays_recent ON music_plays(account_id,started_ns);
CREATE TABLE music_search_rows(kind TEXT NOT NULL,id TEXT NOT NULL,row BIGINT NOT NULL,PRIMARY KEY(kind,id));
CREATE TABLE music_genre_stats(library_id TEXT NOT NULL,genre_id TEXT NOT NULL,album_count BIGINT NOT NULL,track_count BIGINT NOT NULL,PRIMARY KEY(library_id,genre_id));
CREATE TABLE music_artist_stats(library_id TEXT NOT NULL,artist_id TEXT NOT NULL,album_count BIGINT NOT NULL,track_count BIGINT NOT NULL,
 artwork TEXT NOT NULL,artwork_year BIGINT NOT NULL,artwork_album TEXT NOT NULL,PRIMARY KEY(library_id,artist_id));
CREATE INDEX music_artist_stats_by_artist ON music_artist_stats(artist_id);
CREATE INDEX music_tracks_page_id ON music_tracks(library_id,available,id);
CREATE INDEX music_tracks_page_title ON music_tracks(library_id,available,lower(sort_title),id);
CREATE INDEX music_tracks_page_artist ON music_tracks(library_id,available,lower(artist_sort),id);
CREATE INDEX music_tracks_page_added ON music_tracks(library_id,available,added_ns,id);
CREATE INDEX music_tracks_page_year ON music_tracks(library_id,available,year,id);
CREATE INDEX music_tracks_page_shuffle ON music_tracks(library_id,available,shuffle,id);
CREATE INDEX music_tracks_unmatched ON music_tracks(library_id,unmatched,available,path,id);
CREATE INDEX music_albums_by_artist_library ON music_albums(artist_id,library_id,available);
CREATE INDEX music_albums_page_id ON music_albums(library_id,available,id);
CREATE INDEX music_albums_page_title ON music_albums(library_id,available,lower(sort_title),id);
CREATE INDEX music_albums_page_added ON music_albums(library_id,available,added_ns,id);
CREATE INDEX music_albums_page_year ON music_albums(library_id,available,year,id);
CREATE INDEX music_albums_page_shuffle ON music_albums(library_id,available,shuffle,id);
CREATE INDEX music_artists_page_name ON music_artists(lower(sort_name),id);
CREATE INDEX music_artists_page_added ON music_artists(added_ns,id);
CREATE INDEX music_favourites_page ON music_favourites(account_id,created_ns,kind,item_id);
CREATE INDEX music_changes_by_account ON music_changes(account_id,seq);
CREATE TABLE transcode_sources(digest TEXT PRIMARY KEY,info TEXT NOT NULL,probed_ns BIGINT NOT NULL);
CREATE TABLE transcode_jobs(key TEXT PRIMARY KEY,kind TEXT NOT NULL,media_id TEXT NOT NULL,account TEXT NOT NULL,profile TEXT NOT NULL,source_digest TEXT NOT NULL,priority BIGINT NOT NULL,created_ns BIGINT NOT NULL);
CREATE TABLE downloads(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES accounts,device TEXT NOT NULL REFERENCES devices,kind TEXT NOT NULL,item_id TEXT NOT NULL,
 profile TEXT NOT NULL,state TEXT NOT NULL,revision TEXT NOT NULL,created_ns BIGINT NOT NULL,updated_ns BIGINT NOT NULL);
CREATE INDEX downloads_by_device ON downloads(device,kind,item_id,profile);
CREATE INDEX downloads_by_account ON downloads(account,created_ns);
CREATE TABLE download_files(id TEXT PRIMARY KEY,download_id TEXT NOT NULL REFERENCES downloads ON DELETE CASCADE,ordinal BIGINT NOT NULL,kind TEXT NOT NULL,
 media_kind TEXT NOT NULL,item_id TEXT NOT NULL,library_id TEXT NOT NULL,source_digest TEXT NOT NULL,profile TEXT NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,
 mime TEXT NOT NULL,bitrate_kbps BIGINT NOT NULL,estimated_bytes BIGINT NOT NULL,cache_key TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('queued','transcoding','ready','failed','stale')),failure_code TEXT NOT NULL DEFAULT '',bytes BIGINT NOT NULL DEFAULT 0,
 sha256 TEXT NOT NULL DEFAULT '',confirmed_ns BIGINT NOT NULL DEFAULT 0, edition_id TEXT NOT NULL DEFAULT '',UNIQUE(download_id,ordinal));
CREATE INDEX download_files_by_key ON download_files(cache_key);

-- SQLite uses FTS5. PostgreSQL derives these documents from base tables
-- for books and podcasts. Music imports maintain a separately keyed index.
CREATE VIEW book_search AS SELECT id,title,author,narrator,series,0 AS rank,
  search_document(title||' '||author||' '||narrator||' '||series) AS document FROM books;
CREATE INDEX books_document ON books USING gin(search_document(title||' '||author||' '||narrator||' '||series));
CREATE VIEW podcast_search AS
 SELECT id,'show'::text AS kind,title,publisher AS subtitle,0 AS rank,search_document(title||' '||publisher) AS document FROM podcast_shows
 UNION ALL SELECT id,'episode',title,'',0,search_document(title) FROM podcast_episodes;
CREATE INDEX podcast_show_document ON podcast_shows USING gin(search_document(title||' '||publisher));
CREATE INDEX podcast_episode_document ON podcast_episodes USING gin(search_document(title));
CREATE TABLE music_search(kind text NOT NULL,id text NOT NULL,name text NOT NULL,extra text NOT NULL,
 rowid bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,rank integer NOT NULL DEFAULT 0,
 document tsvector GENERATED ALWAYS AS (search_document(name||' '||extra)) STORED);
CREATE INDEX music_document ON music_search USING gin(document);
CREATE FUNCTION prefix_query(text) RETURNS tsquery LANGUAGE SQL IMMUTABLE AS $$
 SELECT to_tsquery('simple',coalesce(string_agg(quote_literal(term)||':*',' & '),''))
 FROM unnest(tsvector_to_array(neptone.search_document($1))) AS term
$$;
CREATE VIEW sequence_heads AS SELECT replace(sequencename::text,'_seq_seq','') AS name, coalesce(last_value,0) AS seq
 FROM pg_catalog.pg_sequences WHERE schemaname='neptone';
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',1,'baseline',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',2,'scan media kind',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',3,'accounts, device state and enrollments',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',4,'idempotency keys',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',5,'pending renewal chain and enrollment misses',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',6,'audit paging index and console session',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',7,'retired device keys',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',8,'server keys',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('core',9,'permanent creation identities',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('audiobook',1,'baseline',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('audiobook',2,'bookmark creation order',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('audiobook',3,'artwork and change feed',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('audiobook',4,'scan overflow',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('podcast',1,'baseline',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('podcast',2,'bookmark creation order',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('podcast',3,'artwork, search and change feed',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('music',1,'catalog and listener state',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('music',2,'search row map, genre statistics and list indexes',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('music',3,'scan report details and cumulative removals',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('music',4,'account state in the change log',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('downloads',1,'baseline',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('downloads',2,'episode edition',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
INSERT INTO enrollment_misses VALUES(1,0);
INSERT INTO music_feed VALUES(1,0);
INSERT INTO book_changes_feed VALUES(1,0);
INSERT INTO podcast_changes_feed VALUES(1,0);
CREATE TABLE transcode_policy(id BIGINT PRIMARY KEY CHECK(id=1),revision TEXT NOT NULL,body TEXT NOT NULL);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('downloads',3,'transcode policy',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
