# playout-headend: the Playout controller only. The player runs on the
# display hosts and is not part of this image.
#
#   docker build -t playout-headend .
#   docker run -d --name playout-headend -p 8080:8080 -v playout-data:/data \
#     -e PLAYOUT_BOOTSTRAP_IDENTITY=admin -e PLAYOUT_BOOTSTRAP_PASSWORD=... \
#     -e AUTHWARE_SESSION_KEY=... playout-headend
#
# The controller links SQLite through CGo, so the build needs a C toolchain.
# It is linked statically against musl, so the same binary runs in the image
# and, extracted with `--target binary`, on any Linux host of that arch:
#
#   docker build --target binary --output type=local,dest=out .

ARG GO_VERSION=1.27
ARG ALPINE=3.23

FROM golang:${GO_VERSION}-alpine${ALPINE} AS build
ARG VERSION=dev
RUN apk add --no-cache build-base
WORKDIR /src
# go.work names sibling checkouts that only exist on a developer machine;
# the image builds against the releases pinned in go.mod.
ENV GOWORK=off CGO_ENABLED=1
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/controller ./cmd/controller
COPY internal ./internal
RUN go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -linkmode external -extldflags '-static'" \
      -o /out/controller ./cmd/controller

# Just the binary, for release artifacts.
FROM scratch AS binary
COPY --from=build /out/controller /playout-controller

FROM alpine:${ALPINE}
# ffmpeg (with ffprobe) transcodes uploaded video and fits images to 1920x1080.
RUN apk add --no-cache ca-certificates ffmpeg tzdata \
 && adduser -S -D -H -u 10001 -h /data -s /sbin/nologin playout \
 && mkdir /data && chown playout /data

COPY --from=build /out/controller /usr/local/bin/playout-controller

ENV PLAYOUT_ADDR=:8080 \
    PLAYOUT_DATA_DIR=/data \
    PLAYOUT_PRODUCTION=true

USER playout
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/playout-controller"]
