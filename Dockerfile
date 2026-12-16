# syntax=docker/dockerfile:1
# Two targets from one build: "agent" and "server" (the default).
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags "-s -w -X github.com/dor1a/mizusaki/internal/buildinfo.Version=${VERSION}" \
      -o /out/ ./cmd/...

# The binaries go in /usr/local/bin, on the default PATH, so docker exec can
# run them by name.
#
# The agent runs docker, git and the repository's wrapper script, which is
# bash. There is no Compose plugin on purpose: it has to be the host's own,
# mounted in, since another version gives the same stack another hash.
#
# ssh is for a repository followed over SSH (R10). It refuses to run as a user
# that /etc/passwd does not name, and looks for its key in the home directory
# named there, so an agent run as the checkout's owner mounts the host's.
FROM alpine:3.23 AS agent
RUN apk add --no-cache bash ca-certificates docker-cli git openssh-client-default tzdata
COPY --from=build /out/mizusaki-agent /usr/local/bin/mizusaki-agent
# The agent's own copy of the repository goes in /data.
RUN install -d -o 65532 -g 65532 -m 0700 /data
USER 65532:65532
ENV MIZUSAKI_AGENT_LISTEN=:7788
EXPOSE 7788
HEALTHCHECK --interval=30s --timeout=5s CMD ["/usr/local/bin/mizusaki-agent", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/mizusaki-agent"]

# The server keeps no state of its own (R8), so it has no data directory.
FROM scratch AS server
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/mizusaki /usr/local/bin/mizusaki
USER 65532:65532
ENV MIZUSAKI_LISTEN=:7787
EXPOSE 7787
HEALTHCHECK --interval=30s --timeout=5s CMD ["/usr/local/bin/mizusaki", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/mizusaki"]
