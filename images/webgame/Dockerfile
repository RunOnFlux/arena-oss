# The sample web game (examples/web-game) and its test client (arena plan P2.G T14, D20, D21), built from the
# repository root, one target each:
#   docker build --build-arg GO_VERSION=<tools/versions.env> --target game   -f images/webgame/Dockerfile .
#   docker build --build-arg GO_VERSION=<tools/versions.env> --target client -f images/webgame/Dockerfile .
# They share images/webgame/VERSION, since the client speaks the game's own protocol (wire/). Flux runs linux/amd64;
# both are also built for arm64, for studios' own machines, cross-compiled by Go in the build stage. Both run as user
# 65532. The game image's ENTRYPOINT is the web-game binary and it has no CMD, so it is run with arguments only:
#   (none)                                            the game server on a slot: five matches, one on each of the
#                                                     ports 7001 to 7005, on TCP (WebSocket, TLS) and UDP
#                                                     (WebTransport), the slot certificate in /data/.arena/tls
#   -page :8080 -api <api> -client-key <key> [-queue default] [-regions <a,b>]   its page instead, and no game
# The build stage's tests cover both (TestWebGame*, TestPageServes); TestPassesConformance runs the image as each
# (examples/web-game/README.md).
ARG GO_VERSION
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY contract/agentapi/ contract/agentapi/
COPY contract/controlapi/ contract/controlapi/
COPY contract/testkit/ contract/testkit/
COPY contract/conformance/ contract/conformance/
COPY framework/ framework/
COPY sdk/go/ sdk/go/
COPY examples/web-game/ examples/web-game/
# TestPassesConformance needs Docker; the game's other tests run here, against the in-process mock agent.
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test -skip TestPassesConformance ./examples/web-game/... \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags=-s -o /out/web-game ./examples/web-game \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags=-s -o /out/web-game-client ./examples/web-game/client

FROM scratch AS client
COPY --from=build /out/web-game-client /web-game-client
USER 65532:65532
ENTRYPOINT ["/web-game-client"]

FROM scratch AS game
COPY --from=build /out/web-game /web-game
USER 65532:65532
EXPOSE 7001-7005/tcp 7001-7005/udp
# No CMD: a page stack passes -page and its flags as the only arguments.
ENTRYPOINT ["/web-game"]
