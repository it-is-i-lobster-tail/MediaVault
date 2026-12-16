# Neptone pilot evidence worksheet

Leave unknowns as blockers. Record versioned evidence without private keys, tokens, raw listening data, or personal library paths.

## Application transport gate

| Evidence | Observed result and artifact |
| --- | --- |
| Build revision, Go patch, certificate policy, client platform | Not yet recorded |
| TCP endpoint and byte-forwarder version/config | Not yet recorded |
| Positive TLS version, exact key-exchange group, both CertificateVerify algorithms and verified path algorithms | Not yet recorded |
| Wrong group, mixed-chain, wrong identity and resumption refusal before HTTP | Not yet recorded |
| Same checks after rotation and restart | Not yet recorded |
| Permission/revocation outcomes, and real playback/seek/reconnect observed | Not yet recorded |
| Negotiation latency, handshake concurrency and CPU, stream startup and seek latency | Not yet recorded |

## Platform inventory

For each leg record the initiating peer and authenticating peer, software/version, where decryption occurs, negotiated key-establishment and authentication algorithms, downgrade/refusal result, and evidence artifact. A mount or a policy name is not transport evidence. For paths classified as strictly local with no network session, record why and how that was shown. Check every hop, including fallback and failover.

| Platform leg | Owner / evidence / blocker |
| --- | --- |
| TCP load balancer dataplane, independent health checks and management | Unknown |
| Kubernetes API, admission, controllers and node agents | Unknown |
| Registry pulls, artifact signing/verification and deployment automation | Unknown |
| Provisioning of client certificates, rotation and revocation | Unknown |
| Client DNS and any infrastructure DNS | Unknown |
| CNI traffic capture including node-originated sources and address translation | Unknown |
| State, media, exchange and backup storage, CSI and replication | Unknown |
| Log forwarding and external monitoring | Unknown |
| Backup transport, keys, immutable retention and restore access | Unknown |

## Storage, failover, and access control

- Confirm state RWOP fencing, concurrent media and exchange mounts, filesystem lock durability, disk exhaustion behavior, and deny-all effective egress. Record kernel, Kubernetes, CNI and CSI versions.
- Confirm one replica after an upgrade and one writer through a lost-node rehearsal. Record observed downtime and recovery point.
- Time the restore on independent storage and verify grants, revoked devices, cross-device rewind protection and byte-range playback before reopen.
- Separate immutable media backup from the state backup. Export backup age and verification evidence without the listening data.
