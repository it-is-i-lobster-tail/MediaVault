CREATE TABLE accounts(id TEXT PRIMARY KEY, role TEXT NOT NULL CHECK(role IN ('listener','operator')));
CREATE TABLE devices(id TEXT PRIMARY KEY, uri TEXT NOT NULL, fingerprint TEXT NOT NULL, account_id TEXT NOT NULL REFERENCES accounts, active INTEGER NOT NULL DEFAULT 1, UNIQUE(uri,fingerprint));
CREATE UNIQUE INDEX unique_device_fingerprint ON devices(fingerprint);
CREATE TABLE libraries(id TEXT PRIMARY KEY);
CREATE TABLE grants(account_id TEXT REFERENCES accounts,library_id TEXT REFERENCES libraries,PRIMARY KEY(account_id,library_id));
CREATE TABLE books(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,title TEXT NOT NULL,author TEXT NOT NULL,narrator TEXT NOT NULL,series TEXT NOT NULL,available INTEGER NOT NULL DEFAULT 1);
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
CREATE TABLE progress(account_id TEXT REFERENCES accounts,book_id TEXT REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account_id,book_id));
CREATE TABLE bookmarks(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts,book_id TEXT NOT NULL REFERENCES books,track_id TEXT NOT NULL REFERENCES tracks,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,label TEXT NOT NULL);
CREATE TABLE scans(library_id TEXT PRIMARY KEY REFERENCES libraries,generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL);
CREATE TABLE audit(id TEXT PRIMARY KEY,actor TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE removal_approvals(library_id TEXT PRIMARY KEY REFERENCES libraries,digest TEXT NOT NULL);
