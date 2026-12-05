# syntax=docker/dockerfile:1
# The binary of the Debian package of my-media-libvips for one suite, built against that suite's libvips after its
# integration tests pass there. From the repository root (deb/package.sh):
#
#   docker build -f plugins/my-media-libvips/deb/Dockerfile --build-arg BASE=ubuntu:noble --output out .
#
# The stages are those of the plugin's Dockerfile, on the suite's image instead of its pinned trixie.
ARG GO_VERSION=1.27.4
ARG BASE=debian:trixie

FROM golang:${GO_VERSION}-trixie AS go

FROM ${BASE} AS deps
RUN apt-get update \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends libvips42t64 \
		libheif-plugin-dav1d libheif-plugin-libde265 \
	&& rm -rf /var/lib/apt/lists/*

FROM deps AS test
RUN apt-get update \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates gcc libc6-dev \
		pkg-config libvips-dev icc-profiles-free \
	&& rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local CGO_ENABLED=1 MY_PLUGIN_REQUIRE_TOOLS=1
WORKDIR /src/plugins/my-media-libvips
COPY go.mod go.sum /src/
COPY plugins/my-media-libvips/go.mod plugins/my-media-libvips/go.sum ./
RUN go mod download
COPY gen /src/gen
COPY internal /src/internal
COPY plugins/my-media-libvips ./
RUN go test -race -count=1 ./...

FROM test AS build
RUN go build -trimpath -ldflags="-s -w" -o /out/my-media-libvips .

FROM scratch
COPY --from=build /out/my-media-libvips /
