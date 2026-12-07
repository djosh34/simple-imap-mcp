#!/bin/sh
# Starts a GreenMail mail server in Docker for the real mail server tests.
# IMAP over TLS on 127.0.0.1:3993, SMTP over TLS on 127.0.0.1:3465. Any login
# works, and mail to an address lands in that user's INBOX.
#
# It makes a certificate for 127.0.0.1 in DIR (default: a new temp dir) and
# prints the variable the tests need:
#
#   eval "$(scripts/greenmail.sh)" && go test ./...
#
# Stop it with: docker rm -f simple-imap-mcp-greenmail
set -eu

dir=${1:-$(mktemp -d)}
mkdir -p "$dir"
name=simple-imap-mcp-greenmail

openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj /CN=localhost \
	-addext subjectAltName=IP:127.0.0.1,DNS:localhost \
	-keyout "$dir/key.pem" -out "$dir/ca.pem" 2>/dev/null
openssl pkcs12 -export -in "$dir/ca.pem" -inkey "$dir/key.pem" \
	-out "$dir/greenmail.p12" -passout pass:changeit -name greenmail
chmod 644 "$dir/greenmail.p12"

docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" \
	-p 127.0.0.1:3993:3993 -p 127.0.0.1:3465:3465 \
	-v "$dir/greenmail.p12:/home/greenmail/greenmail.p12:ro" \
	-e GREENMAIL_OPTS="-Dgreenmail.setup.test.imaps -Dgreenmail.setup.test.smtps -Dgreenmail.hostname=0.0.0.0 -Dgreenmail.auth.disabled -Dgreenmail.tls.keystore.file=/home/greenmail/greenmail.p12 -Dgreenmail.tls.keystore.password=changeit" \
	greenmail/standalone:2.1.3 >/dev/null

# Wait until IMAP answers over TLS with our certificate.
i=0
until echo | openssl s_client -connect 127.0.0.1:3993 -CAfile "$dir/ca.pem" -verify_return_error >/dev/null 2>&1; do
	i=$((i + 1))
	if [ "$i" -gt 60 ]; then
		docker logs "$name" >&2
		echo "greenmail did not start" >&2
		exit 1
	fi
	sleep 1
done

echo "export REALMAIL_CA=$dir/ca.pem"
