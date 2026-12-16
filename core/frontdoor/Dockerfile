# The front door: the only listener clients reach. HAProxy 3.2 on
# OpenSSL 3.5, because Go's TLS 1.3 server cannot be limited to
# AES-256-GCM and OpenSSL can.
FROM mirror.gcr.io/library/haproxy:3.2-trixie@sha256:1333a4043a1ede2a5573958dc4cd640248c14f67d046b4db25b7d089ab0dc30f
COPY haproxy.cfg /usr/local/etc/haproxy/haproxy.cfg
# The image's haproxy user (99); the config binds only unprivileged ports.
USER haproxy
EXPOSE 8443
