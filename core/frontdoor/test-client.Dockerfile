# The client for independent_test.py: Python on OpenSSL 3.5, so its default
# ClientHello offers X25519MLKEM768 whatever the host has (CI's Ubuntu ships
# OpenSSL 3.0), plus a static docker CLI so the script can read the front
# door's log through the host's Docker socket. Test-only.
FROM mirror.gcr.io/library/docker:28-cli@sha256:625d9431a9f54c5a2bc90f24f0e1c3d55b1349fd857dd85035f98c2c9acbdd4d AS cli
FROM mirror.gcr.io/library/python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7
COPY --from=cli /usr/local/bin/docker /usr/local/bin/docker
