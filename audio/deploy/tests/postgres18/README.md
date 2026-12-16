# PostgreSQL 18 transport compatibility

Run `make test-postgres18` from the source root. Docker builds a test-only Go executable and runs a disposable PostgreSQL 18 cluster without an external network. The test generates short-lived credentials on a private tmpfs. The production API does not link this program.

The test enforces TLS 1.3, hostname and CA verification, certificate authentication, X25519MLKEM768 hybrid key exchange and ML-DSA-65 signatures. Both peers load the restricted OpenSSL policy. The Go executable examines each negotiated session, the local certificate and verified server chain before sending SQL. The SQL checks the peer identity observed by PostgreSQL. Two sessions each run a rollback and a commit. Separate processes check rejection of an incorrect hostname, a missing client certificate, a classical-only group and a classical-only signature policy.

The pinned server image supplies its own runtime libpq. The probe reports that library version separately and requires PostgreSQL major version 18. The builder uses distribution headers for the stable libpq ABI.

Run `make test-postgres-app` for the [application suite](../../../docs/storage.md#qualification-and-changes). It uses a separate tagged database adapter, application schema, standard route contracts, real transcoding, backup and transfer tests, and a pair of API binaries for shutdown and session-loss takeover tests. A separate physical replica drill checks synchronous TLS streaming, promotion, retained access decisions and replay after an immediate primary shutdown. The clusters and all client identities are disposable.
