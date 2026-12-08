# The server as a small static image. CI builds it for linux/amd64 and
# linux/arm64 and pushes it to ghcr.io/djosh34/simple-imap-mcp.
#
#   docker build -t simple-imap-mcp .

FROM --platform=$BUILDPLATFORM golang:1.27.2-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags=-s -o /simple-imap-mcp . \
	&& mkdir /state

# distroless/static has CA certificates and a non-root user, and no shell.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /simple-imap-mcp /usr/local/bin/simple-imap-mcp
# The default place for state_file, owned by the non-root user, so a volume
# mounted here starts out writable.
COPY --from=build --chown=nonroot:nonroot /state /var/lib/simple-imap-mcp
ENTRYPOINT ["/usr/local/bin/simple-imap-mcp"]
CMD ["-config", "/etc/simple-imap-mcp.yaml"]
