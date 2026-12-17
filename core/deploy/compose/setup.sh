#!/bin/sh
# Run by the `setup` service, as root, before anything else starts.
set -eu
umask 077

# The server and the worker run as 65532 and keep their directories 0700.
chown 65532:65532 /vol/data /vol/scratch /vol/backups
chmod 0700 /vol/data /vol/scratch /vol/backups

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
