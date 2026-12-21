# The Go runtime of FluxArena (arena plan P2.8 D8, D10, T05): the image every Go code build runs on, so a studio pushes
# a code bundle, not an image. Built from the repository root:
#   docker build --platform linux/amd64 --build-arg GO_VERSION=<tools/versions.env> \
#     --build-arg VERSION=<images/runtime-go/VERSION> -f images/runtime-go/Dockerfile .
# Its first process is the launcher, as root: it takes the desired state from the slot's agent (AGENT_URL, with
# LAUNCHER_KEY), and runs the version the agent put in /data/.arena/code/<sha256>/ under the sandbox, as the slot's
# own user (launcher/README.md). linux/amd64 only: the sandbox's call filter is amd64's, and Flux runs amd64.
# Beside the launcher it holds only what a static Go server may read: CA certificates, time zones, a user database
# with root and nobody (the slot's drawn user has no entry: HOME and the environment say what it needs), and /tmp, a
# link to the game's own /data/tmp. runtimeApi 1 is this contract: the launcher's environment (ARENA_PORTS, ARENA_DATA_DIR,
# AGENT_URL, FLUX_APP_NAME, HOME, TMPDIR, GAME_LOG_DIR, GAME_DUMP_DIR, GOMEMLIMIT, GOMAXPROCS) and these files.
ARG GO_VERSION
FROM golang:${GO_VERSION} AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY launcher/ launcher/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test ./launcher/api/ ./launcher/bundle/... ./launcher/cmd/launcher/ \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -X main.version=${VERSION}" -o /out/launcher ./launcher/cmd/launcher \
 && mkdir -p /out/root/etc/ssl/certs /out/root/usr/share /out/root/data \
 && cp /etc/ssl/certs/ca-certificates.crt /out/root/etc/ssl/certs/ \
 && cp -r /usr/local/go/lib/time/zoneinfo.zip /out/root/zoneinfo.zip \
 && ln -s /data/tmp /out/root/tmp \
 && printf 'root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin\n' > /out/root/etc/passwd \
 && printf 'root:x:0:\nnogroup:x:65534:\n' > /out/root/etc/group

FROM scratch
ARG VERSION=dev
LABEL org.opencontainers.image.title="FluxArena Go runtime" \
      io.fluxarena.runtime="go" io.fluxarena.runtime-api="1" io.fluxarena.version="${VERSION}"
COPY --from=build /out/root/ /
COPY --from=build /out/launcher /launcher
ENV ZONEINFO=/zoneinfo.zip
ENTRYPOINT ["/launcher"]
