-- Music, audiobooks and podcasts. Accounts and devices are the core ones
-- (users, devices); rows a user or device owns go with it.
-- Ids are 32 hex characters; times are unix seconds, or nanoseconds in
-- columns named *_ns.

-- Shared by music, audiobooks and podcasts: libraries (named in the
-- configuration), grants, manifest scans, the audit log, idempotency keys.
CREATE TABLE audio_libraries(id TEXT PRIMARY KEY);
CREATE TABLE grants(account_id TEXT REFERENCES users(id) ON DELETE CASCADE,library_id TEXT REFERENCES audio_libraries(id),PRIMARY KEY(account_id,library_id));
CREATE TABLE audio_scans(library_id TEXT PRIMARY KEY REFERENCES audio_libraries(id),generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL, media_kind TEXT NOT NULL DEFAULT 'audiobook' CHECK(media_kind IN ('audiobook','music')));
CREATE TABLE audit(id TEXT PRIMARY KEY,actor TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE removal_approvals(library_id TEXT PRIMARY KEY REFERENCES audio_libraries(id),digest TEXT NOT NULL);
CREATE TABLE idempotency(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,key TEXT NOT NULL,fingerprint TEXT NOT NULL,status INTEGER NOT NULL,etag TEXT NOT NULL,location TEXT NOT NULL,content_type TEXT NOT NULL,body BLOB NOT NULL,created_ns INTEGER NOT NULL,PRIMARY KEY(account_id,key));
CREATE INDEX idempotency_by_age ON idempotency(created_ns);
CREATE INDEX audit_by_time ON audit(created DESC, id DESC);
CREATE TABLE server_keys(name TEXT PRIMARY KEY,key BLOB NOT NULL,created_ns INTEGER NOT NULL);
CREATE TABLE creation_keys(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,key TEXT NOT NULL,fingerprint TEXT NOT NULL,module TEXT NOT NULL,object_id TEXT NOT NULL,PRIMARY KEY(account_id,key));

-- Audiobooks.
CREATE TABLE books(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES audio_libraries(id),title TEXT NOT NULL,author TEXT NOT NULL,narrator TEXT NOT NULL,series TEXT NOT NULL,available INTEGER NOT NULL DEFAULT 1, artwork TEXT NOT NULL DEFAULT '', added_ns INTEGER NOT NULL DEFAULT 0);
CREATE INDEX books_by_library ON books(library_id,id);
CREATE VIRTUAL TABLE book_search USING fts5(id UNINDEXED,title,author,narrator,series,tokenize='unicode61');
CREATE TRIGGER book_search_insert AFTER INSERT ON books BEGIN
 INSERT INTO book_search VALUES(new.id,new.title,new.author,new.narrator,new.series);
END;
CREATE TRIGGER book_search_update AFTER UPDATE OF title,author,narrator,series ON books BEGIN
 DELETE FROM book_search WHERE id=old.id;
 INSERT INTO book_search VALUES(new.id,new.title,new.author,new.narrator,new.series);
END;
CREATE TRIGGER book_search_delete AFTER DELETE ON books BEGIN
 DELETE FROM book_search WHERE id=old.id;
END;
CREATE TABLE tracks(id TEXT PRIMARY KEY,book_id TEXT NOT NULL REFERENCES books,path TEXT NOT NULL,digest TEXT NOT NULL,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,duration_ms INTEGER NOT NULL,codec TEXT NOT NULL,ordinal INTEGER NOT NULL,chapters BLOB NOT NULL,available INTEGER NOT NULL DEFAULT 1);
CREATE INDEX tracks_by_book ON tracks(book_id,ordinal);
CREATE TABLE progress(account_id TEXT REFERENCES users(id) ON DELETE CASCADE,book_id TEXT REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account_id,book_id));
CREATE TABLE bookmarks(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,book_id TEXT NOT NULL REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,label TEXT NOT NULL, created_seq INTEGER NOT NULL DEFAULT 0);
CREATE INDEX books_by_artwork ON books(artwork) WHERE artwork<>'';
CREATE INDEX books_by_added ON books(library_id,added_ns);
CREATE INDEX progress_by_account ON progress(account_id,updated);
CREATE INDEX bookmarks_by_account ON bookmarks(account_id,book_id);
CREATE TABLE book_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX book_changes_by_key ON book_changes(library_id,account_id,kind,item_id);
CREATE INDEX book_changes_by_time ON book_changes(at_ns);
CREATE TABLE book_changes_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO book_changes_feed VALUES(1,0);
CREATE TABLE book_scans(library_id TEXT PRIMARY KEY,overflow INTEGER NOT NULL,error_codes TEXT NOT NULL);

-- Podcasts.
CREATE TABLE podcast_shows(id TEXT PRIMARY KEY, source TEXT NOT NULL UNIQUE, library TEXT NOT NULL REFERENCES audio_libraries(id), title TEXT NOT NULL, publisher TEXT NOT NULL, generation INTEGER NOT NULL DEFAULT 0, refreshed INTEGER NOT NULL DEFAULT 0, artwork TEXT NOT NULL DEFAULT '');
CREATE TABLE podcast_episodes(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,show_id TEXT NOT NULL REFERENCES podcast_shows, source_key TEXT NOT NULL, title TEXT NOT NULL, notes TEXT NOT NULL,published TEXT NOT NULL,seen_generation INTEGER NOT NULL,status TEXT NOT NULL,current_edition TEXT, artwork TEXT NOT NULL DEFAULT '', added_ns INTEGER NOT NULL DEFAULT 0, UNIQUE(show_id,source_key));
CREATE INDEX podcast_episodes_show ON podcast_episodes(show_id,seq);
CREATE TABLE podcast_blobs(library TEXT REFERENCES audio_libraries(id),digest TEXT,size INTEGER NOT NULL,mtime INTEGER NOT NULL,present INTEGER NOT NULL,PRIMARY KEY(library,digest));
CREATE TABLE podcast_editions(id TEXT PRIMARY KEY,episode TEXT NOT NULL REFERENCES podcast_episodes(id),digest TEXT NOT NULL,codec TEXT NOT NULL,duration INTEGER NOT NULL,UNIQUE(episode,digest));
CREATE INDEX podcast_editions_blob ON podcast_editions(digest);
CREATE TABLE podcast_receipts(source TEXT NOT NULL,batch TEXT NOT NULL,generation INTEGER NOT NULL,report_digest TEXT NOT NULL,committed INTEGER NOT NULL,PRIMARY KEY(source,batch));
CREATE TABLE podcast_reservation_uses(source TEXT NOT NULL,reservation TEXT NOT NULL,PRIMARY KEY(source,reservation));
CREATE TABLE podcast_follows(account TEXT REFERENCES users(id) ON DELETE CASCADE,show_id TEXT REFERENCES podcast_shows,after_seq INTEGER NOT NULL,PRIMARY KEY(account,show_id));
CREATE TABLE podcast_states(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id),read INTEGER NOT NULL DEFAULT 0,pin INTEGER NOT NULL DEFAULT 0,played INTEGER NOT NULL DEFAULT 0,played_at INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(account,episode));
CREATE TABLE podcast_progress(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position INTEGER NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account,episode));
CREATE TABLE podcast_queue(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id),ordinal INTEGER NOT NULL,PRIMARY KEY(account,episode),UNIQUE(account,ordinal));
CREATE TABLE podcast_queue_revisions(account TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,revision TEXT NOT NULL, updated INTEGER NOT NULL DEFAULT 0);
CREATE TABLE podcast_bookmarks(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,episode TEXT NOT NULL REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position INTEGER NOT NULL,label TEXT NOT NULL, created_seq INTEGER NOT NULL DEFAULT 0);
CREATE INDEX podcast_shows_artwork ON podcast_shows(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_artwork ON podcast_episodes(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_added ON podcast_episodes(added_ns);
CREATE INDEX podcast_progress_account ON podcast_progress(account,updated);
CREATE TABLE podcast_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX podcast_changes_by_key ON podcast_changes(library_id,account_id,kind,item_id);
CREATE INDEX podcast_changes_by_account ON podcast_changes(account_id,kind,item_id);
CREATE INDEX podcast_changes_by_time ON podcast_changes(at_ns);
CREATE TABLE podcast_changes_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO podcast_changes_feed VALUES(1,0);
CREATE VIRTUAL TABLE podcast_search USING fts5(id UNINDEXED,kind UNINDEXED,title,subtitle,tokenize='unicode61');
CREATE TRIGGER podcast_search_show_insert AFTER INSERT ON podcast_shows BEGIN
 INSERT INTO podcast_search VALUES(new.id,'show',new.title,new.publisher);
END;
CREATE TRIGGER podcast_search_show_update AFTER UPDATE OF title,publisher ON podcast_shows BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
 INSERT INTO podcast_search VALUES(new.id,'show',new.title,new.publisher);
END;
CREATE TRIGGER podcast_search_show_delete AFTER DELETE ON podcast_shows BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
END;
CREATE TRIGGER podcast_search_episode_insert AFTER INSERT ON podcast_episodes BEGIN
 INSERT INTO podcast_search VALUES(new.id,'episode',new.title,'');
END;
CREATE TRIGGER podcast_search_episode_update AFTER UPDATE OF title ON podcast_episodes BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
 INSERT INTO podcast_search VALUES(new.id,'episode',new.title,'');
END;
CREATE TRIGGER podcast_search_episode_delete AFTER DELETE ON podcast_episodes BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
END;

-- Music.
CREATE TABLE music_scans(library_id TEXT PRIMARY KEY REFERENCES audio_libraries(id),generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL, overflow INTEGER NOT NULL DEFAULT 0, error_codes TEXT NOT NULL DEFAULT '{}', unapproved_removed INTEGER NOT NULL DEFAULT 0, peak_tracks INTEGER NOT NULL DEFAULT 0);
CREATE TABLE music_artists(id TEXT PRIMARY KEY,name TEXT NOT NULL,sort_name TEXT NOT NULL,mbid TEXT NOT NULL,added_ns INTEGER NOT NULL,shuffle INTEGER NOT NULL);
CREATE TABLE music_albums(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES audio_libraries(id),title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,
 compilation INTEGER NOT NULL,year INTEGER NOT NULL,original_year INTEGER NOT NULL,mb_release TEXT NOT NULL,mb_release_group TEXT NOT NULL,rg_gain REAL,rg_peak REAL,artwork TEXT NOT NULL,
 disc_count INTEGER NOT NULL,track_count INTEGER NOT NULL,duration_ms INTEGER NOT NULL,added_ns INTEGER NOT NULL,available INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_albums_by_library ON music_albums(library_id,available);
CREATE INDEX music_albums_by_artist ON music_albums(artist_id);
CREATE TABLE music_tracks(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES audio_libraries(id),album_id TEXT NOT NULL REFERENCES music_albums,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_sort TEXT NOT NULL,
 disc INTEGER NOT NULL,number INTEGER NOT NULL,year INTEGER NOT NULL,compilation INTEGER NOT NULL,mb_recording TEXT NOT NULL,mb_track TEXT NOT NULL,mb_release TEXT NOT NULL,mb_artists TEXT NOT NULL,
 rg_track_gain REAL,rg_track_peak REAL,rg_album_gain REAL,rg_album_peak REAL,artwork TEXT NOT NULL,
 version TEXT NOT NULL,path TEXT NOT NULL,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,
 bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 added_ns INTEGER NOT NULL,available INTEGER NOT NULL,vanished_ns INTEGER NOT NULL,unmatched INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_tracks_by_library ON music_tracks(library_id,available);
CREATE INDEX music_tracks_by_album ON music_tracks(album_id,disc,number);
CREATE INDEX music_tracks_by_recording ON music_tracks(library_id,mb_recording);
CREATE TABLE music_files(library_id TEXT NOT NULL REFERENCES audio_libraries(id),path TEXT NOT NULL,digest TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,
 codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 PRIMARY KEY(library_id,path));
CREATE INDEX music_files_by_track ON music_files(track_id);
CREATE TABLE music_track_artists(track_id TEXT NOT NULL REFERENCES music_tracks,ordinal INTEGER NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,PRIMARY KEY(track_id,ordinal));
CREATE INDEX music_track_artists_by_artist ON music_track_artists(artist_id);
CREATE TABLE music_genres(id TEXT PRIMARY KEY,name TEXT NOT NULL);
CREATE TABLE music_track_genres(track_id TEXT NOT NULL REFERENCES music_tracks,genre_id TEXT NOT NULL REFERENCES music_genres,PRIMARY KEY(track_id,genre_id));
CREATE INDEX music_track_genres_by_genre ON music_track_genres(genre_id);
CREATE TABLE music_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,library_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,generation INTEGER NOT NULL,at_ns INTEGER NOT NULL, account_id TEXT NOT NULL DEFAULT '');
CREATE INDEX music_changes_by_library ON music_changes(library_id,seq);
CREATE TABLE music_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO music_feed VALUES(1,0);
CREATE TABLE music_playlists(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,name TEXT NOT NULL,description TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX music_playlists_by_account ON music_playlists(account_id);
CREATE TABLE music_playlist_entries(id TEXT PRIMARY KEY,playlist_id TEXT NOT NULL REFERENCES music_playlists ON DELETE CASCADE,ordinal INTEGER NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,added_ns INTEGER NOT NULL);
CREATE INDEX music_playlist_entries_by_playlist ON music_playlist_entries(playlist_id,ordinal);
CREATE INDEX music_playlist_entries_by_track ON music_playlist_entries(track_id);
CREATE TABLE music_favourites(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL CHECK(kind IN ('artist','album','music_track')),item_id TEXT NOT NULL,created_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE INDEX music_favourites_recent ON music_favourites(account_id,created_ns);
CREATE TABLE music_ratings(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL CHECK(kind IN ('album','music_track')),item_id TEXT NOT NULL,rating INTEGER NOT NULL CHECK(rating BETWEEN 1 AND 5),updated_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE TABLE music_queues(account_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,revision TEXT NOT NULL,state TEXT NOT NULL,updated_ns INTEGER NOT NULL,device_id TEXT NOT NULL);
CREATE TABLE music_plays(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,play_id TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,started_ns INTEGER NOT NULL,played_ms INTEGER NOT NULL,completed INTEGER NOT NULL,fingerprint TEXT NOT NULL,received_ns INTEGER NOT NULL,PRIMARY KEY(account_id,play_id));
CREATE INDEX music_plays_recent ON music_plays(account_id,started_ns);
CREATE VIRTUAL TABLE music_search USING fts5(kind,id UNINDEXED,name,extra,tokenize='unicode61',prefix='1 2 3');
CREATE TABLE music_search_rows(kind TEXT NOT NULL,id TEXT NOT NULL,row INTEGER NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
CREATE TABLE music_genre_stats(library_id TEXT NOT NULL,genre_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,PRIMARY KEY(library_id,genre_id)) WITHOUT ROWID;
CREATE TABLE music_artist_stats(library_id TEXT NOT NULL,artist_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,
 artwork TEXT NOT NULL,artwork_year INTEGER NOT NULL,artwork_album TEXT NOT NULL,PRIMARY KEY(library_id,artist_id)) WITHOUT ROWID;
CREATE INDEX music_artist_stats_by_artist ON music_artist_stats(artist_id);
CREATE INDEX music_tracks_page_id ON music_tracks(library_id,available,id);
CREATE INDEX music_tracks_page_title ON music_tracks(library_id,available,sort_title COLLATE NOCASE,id);
CREATE INDEX music_tracks_page_artist ON music_tracks(library_id,available,artist_sort COLLATE NOCASE,id);
CREATE INDEX music_tracks_page_added ON music_tracks(library_id,available,added_ns,id);
CREATE INDEX music_tracks_page_year ON music_tracks(library_id,available,year,id);
CREATE INDEX music_tracks_page_shuffle ON music_tracks(library_id,available,shuffle,id);
CREATE INDEX music_tracks_unmatched ON music_tracks(library_id,unmatched,available,path,id);
CREATE INDEX music_albums_by_artist_library ON music_albums(artist_id,library_id,available);
CREATE INDEX music_albums_page_id ON music_albums(library_id,available,id);
CREATE INDEX music_albums_page_title ON music_albums(library_id,available,sort_title COLLATE NOCASE,id);
CREATE INDEX music_albums_page_added ON music_albums(library_id,available,added_ns,id);
CREATE INDEX music_albums_page_year ON music_albums(library_id,available,year,id);
CREATE INDEX music_albums_page_shuffle ON music_albums(library_id,available,shuffle,id);
CREATE INDEX music_artists_page_name ON music_artists(sort_name COLLATE NOCASE,id);
CREATE INDEX music_artists_page_added ON music_artists(added_ns,id);
CREATE INDEX music_favourites_page ON music_favourites(account_id,created_ns,kind,item_id);
CREATE INDEX music_changes_by_account ON music_changes(account_id,seq);

-- Audio transcoding and offline downloads.
CREATE TABLE transcode_sources(digest TEXT PRIMARY KEY,info TEXT NOT NULL,probed_ns INTEGER NOT NULL);
CREATE TABLE transcode_jobs(key TEXT PRIMARY KEY,kind TEXT NOT NULL,media_id TEXT NOT NULL,account TEXT NOT NULL,profile TEXT NOT NULL,source_digest TEXT NOT NULL,priority INTEGER NOT NULL,created_ns INTEGER NOT NULL);
CREATE TABLE audio_downloads(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,device TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,kind TEXT NOT NULL,item_id TEXT NOT NULL,
 profile TEXT NOT NULL,state TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX audio_downloads_by_device ON audio_downloads(device,kind,item_id,profile);
CREATE INDEX audio_downloads_by_account ON audio_downloads(account,created_ns);
CREATE TABLE download_files(id TEXT PRIMARY KEY,download_id TEXT NOT NULL REFERENCES audio_downloads(id) ON DELETE CASCADE,ordinal INTEGER NOT NULL,kind TEXT NOT NULL,
 media_kind TEXT NOT NULL,item_id TEXT NOT NULL,library_id TEXT NOT NULL,source_digest TEXT NOT NULL,profile TEXT NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,
 mime TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,estimated_bytes INTEGER NOT NULL,cache_key TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('queued','transcoding','ready','failed','stale')),failure_code TEXT NOT NULL DEFAULT '',bytes INTEGER NOT NULL DEFAULT 0,
 sha256 TEXT NOT NULL DEFAULT '',confirmed_ns INTEGER NOT NULL DEFAULT 0, edition_id TEXT NOT NULL DEFAULT '',UNIQUE(download_id,ordinal));
CREATE INDEX download_files_by_key ON download_files(cache_key);
CREATE TABLE transcode_policy(id INTEGER PRIMARY KEY CHECK(id=1),revision TEXT NOT NULL,body TEXT NOT NULL);
