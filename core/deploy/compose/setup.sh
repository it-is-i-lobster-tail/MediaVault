#!/bin/sh
# Run by the `setup` service, as root, before anything else starts.
set -eu
umask 077

# The server and the worker run as 65532 and keep their directories 0700
# (the server refuses a store directory others may write to).
chown 65532:65532 /vol/data /vol/store /vol/scratch
chmod 0700 /vol/data /vol/store /vol/scratch

# The key file (MEDIAVAULT_KEY_FILE), the same format as `mediavault
# keys init` writes, made once: every server secret comes from its server
# line and its root key wraps the library keys. A file that is already
# there is left alone; it lives beside the other secrets, never in the
# data volume, and needs a backup of its own.
if [ ! -s /secrets/keys ]; then
	b64u() { openssl rand 32 | openssl base64 -A | tr '+/' '-_' | tr -d '='; }
	printf 'mediavault-keyfile v1\nroot %s\nserver %s\n' "$(b64u)" "$(b64u)" > /secrets/.keys.tmp
	chown 65532:65532 /secrets/.keys.tmp
	chmod 0400 /secrets/.keys.tmp
	mv /secrets/.keys.tmp /secrets/keys
	echo "setup: made the key file secrets/keys; back it up: without it the encrypted media cannot be read"
fi

# The front door's certificate: ECDSA P-256, the only kind its profile
# serves. A bundle that is already there (your own: leaf, chain, key) is
# left alone.
if [ ! -s /tls/bundle.pem ]; then
	host=${MEDIAVAULT_PUBLIC_URL#*://}
	host=${host%%/*}
	case $host in
	\[*) host=${host#\[}; host=${host%%\]*} ;;
	*) host=${host%%:*} ;;
	esac
	[ -n "$host" ] || { echo "setup: MEDIAVAULT_PUBLIC_URL has no host" >&2; exit 1; }
	case $host in
	*[!0-9.]*) case $host in *:*) san="IP:$host" ;; *) san="DNS:$host" ;; esac ;;
	*) san="IP:$host" ;;
	esac
	cd /tmp
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha384 -nodes \
		-keyout key.pem -out cert.pem -days 825 -subj "/CN=$host" \
		-addext "subjectAltName=$san" -addext "basicConstraints=critical,CA:FALSE" \
		-addext "keyUsage=critical,digitalSignature" -addext "extendedKeyUsage=serverAuth" 2>/dev/null
	cat cert.pem key.pem > /tls/bundle.pem
	cp cert.pem /tls/cert.pem
	chmod 0644 /tls/cert.pem
	echo "setup: made a self-signed certificate for $host (tls/cert.pem is the part to trust on your devices)"
fi
# HAProxy reads the bundle as its own user and nobody else may.
chown "$(id -u haproxy):$(id -g haproxy)" /tls/bundle.pem
chmod 0400 /tls/bundle.pem
