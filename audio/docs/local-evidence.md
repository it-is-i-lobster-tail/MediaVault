# Local verification · 12 December 2026

| Check | Observed |
| --- | --- |
| Go toolchain | Go 1.27.5 on Linux amd64; archive verified against the official published SHA-256. |
| Application tests | `go test -race ./...` and `go vet ./...` passed. Includes positive strict mutual TLS and refusal of TLS 1.2, classical group, no client certificate, wrong CA, wrong hostname and classical server leaf. A client cache could not negotiate resumption. |
| Audio and HTTP | Real API, scanner and Go CLI through an opaque local TCP relay. Synthetic MP3 and AAC/M4B decoded after a seek. HTTP tests covered HEAD, 200/206/304/416, If-Range, and Unicode text search. |
| Authorization and progress | CA-valid unknown device denied. Operator had no implicit media grant. Two listener devices shared state, stale update returned 412 after rewind, second client resumed, revocation prevented follow-up audio and interrupted a simulated blocked response. |
| Catalog | Decoder fixtures and fuzz run; missing sentinel/partial generation retain previous catalog; unique move preserves IDs and positions; all-removal requires an exact offline digest; same-size replaced media rejected. |
| Recovery | Clean application restart retained position and revocation. A snapshot copied to an independent scratch directory matched its checksum and passed SQLite integrity and selected-state checks. This is not a timed full Kubernetes restore. |
| Packaging | Helm contract passed six tests (including invalid values); strict schema validation accepted 13 rendered Kubernetes objects across bootstrap and serve. Pinned FFprobe 9.1 static build had only the file protocol and scanned AAC and MP3 fixtures. |
| Outstanding | No physical sound, live Kubernetes policies/fencing, production networking or PKI, human-facing pause capture, target capacity, signed release, or actual RPO/RTO sign-off. |

Do not use the disposable pilot keys for a real deployment. The platform owner must verify the complete transport inventory separately from the application.
