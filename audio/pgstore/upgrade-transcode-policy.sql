BEGIN;
SET LOCAL search_path TO neptone;
CREATE TABLE transcode_policy(id BIGINT PRIMARY KEY CHECK(id=1),revision TEXT NOT NULL,body TEXT NOT NULL);
INSERT INTO schema_migrations(module,version,name,applied_ns) VALUES('downloads',3,'transcode policy',(extract(epoch FROM transaction_timestamp())*1000000000)::bigint);
COMMIT;
