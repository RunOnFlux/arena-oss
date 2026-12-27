# The runtime of FluxArena's fleet (arena plan P2.8 container lending D24, T10): one image that runs every code build, Go
# bundles and native Linux servers (C, C++, .NET, Godot and other engines), so any free server takes any game's code.
# Built from the repository root:
#   docker build --platform linux/amd64 --build-arg GO_VERSION=<tools/versions.env> \
#     --build-arg VERSION=<images/runtime/VERSION> -f images/runtime/Dockerfile .
# Its first process is the launcher, as root: it takes the desired state from the slot's agent (AGENT_URL, with
# LAUNCHER_KEY), and runs the version the agent put in /data/.arena/code/<sha256>/ under the sandbox, as the slot's
# own user (launcher/README.md). linux/amd64 only: the sandbox's call filter is amd64's, and Flux runs amd64.
#
# go, runtimeApi 1: what images/runtime-go gives: CA certificates, time zones, a user database with root and nobody, and
# /tmp, a link to the game's own /data/tmp.
# native, runtimeApi 1: the same, and the C library with its loader and the libraries of launcher/native.Libraries, from
# Debian stable, with its one locale, C.UTF-8. Those libraries and the glibc version are what arena build and the launcher
# check a server against, and TestRuntimeImage/libraries fails when they differ from the image. No shell, no package tool,
# no setuid file.
#
# Debian is pinned by digest: a security fix of a library comes with a new digest here and a new VERSION.
ARG GO_VERSION
FROM golang:${GO_VERSION} AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY launcher/ launcher/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local go test ./launcher/api/ ./launcher/bundle/... ./launcher/native/ ./launcher/cmd/launcher/ \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -X main.version=${VERSION}" -o /out/launcher ./launcher/cmd/launcher \
 && mkdir -p /out/root/etc/ssl/certs /out/root/usr/lib/ssl /out/root/data \
 && cp /etc/ssl/certs/ca-certificates.crt /out/root/etc/ssl/certs/ \
 && ln -s /etc/ssl/certs /out/root/usr/lib/ssl/certs \
 && ln -s /etc/ssl/certs/ca-certificates.crt /out/root/usr/lib/ssl/cert.pem \
 && cp /usr/local/go/lib/time/zoneinfo.zip /out/root/zoneinfo.zip \
 && ln -s /data/tmp /out/root/tmp \
 && printf 'root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin\n' > /out/root/etc/passwd \
 && printf 'root:x:0:\nnogroup:x:65534:\n' > /out/root/etc/group \
 && printf 'passwd: files\ngroup: files\nhosts: files dns\n' > /out/root/etc/nsswitch.conf

FROM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS debian
# The files of each library, as Debian lays them out, with their licences; ldd fails the build if one of them needs a
# library that is not here.
RUN set -eu; lib=/usr/lib/x86_64-linux-gnu; out=/out$lib; \
    mkdir -p "$out" /out/usr/lib64 /out/usr/share; \
    for f in ld-linux-x86-64.so.2 libc.so.6 libm.so.6 libmvec.so.1 libdl.so.2 libpthread.so.0 librt.so.1 libresolv.so.2 \
      libutil.so.1 libanl.so.1 libgcc_s.so.1 libstdc++.so.6 libz.so.1 libssl.so.3 libcrypto.so.3 libzstd.so.1; do \
      cp -L "$lib/$f" "$out/$f"; chmod 0755 "$out/$f"; done; \
    for f in "$out"/*; do ldd "$f" | while read -r name _ path _; do \
      case "$path" in "$lib"/*|/lib/*) [ -e "$out/$name" ] || { echo "$f needs $name" >&2; exit 1; };; esac; done; done; \
    ln -s usr/lib /out/lib; ln -s usr/lib64 /out/lib64; \
    ln -s ../lib/x86_64-linux-gnu/ld-linux-x86-64.so.2 /out/usr/lib64/ld-linux-x86-64.so.2; \
    cp -a /usr/share/zoneinfo /out/usr/share/zoneinfo; \
    mkdir /out/usr/lib/locale; cp -a /usr/lib/locale/C.utf8 /out/usr/lib/locale/; \
    for p in libc6 libgcc-s1 libstdc++6 zlib1g libssl3t64 libzstd1; do \
      mkdir -p "/out/usr/share/doc/$p"; cp -L "/usr/share/doc/$p/copyright" "/out/usr/share/doc/$p/"; done

FROM scratch
ARG VERSION=dev
LABEL org.opencontainers.image.title="FluxArena runtime" \
      io.fluxarena.runtime="go,native" io.fluxarena.runtime-api="1" io.fluxarena.version="${VERSION}"
COPY --from=debian /out/ /
COPY --from=build /out/root/ /
COPY --from=build /out/launcher /launcher
ENV ZONEINFO=/zoneinfo.zip
ENTRYPOINT ["/launcher"]
