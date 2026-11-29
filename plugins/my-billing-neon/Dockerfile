# syntax=docker/dockerfile:1
# Build from the repository root: docker build -f plugins/my-billing-neon/Dockerfile .
#
#   deps     what the plugin runs with: the CA certificates of Neon's API
#   test     deps with Go, for the tests: docker run --rm $(docker build -q --target test ...)
#   runtime  deps with the plugin (the default target)
ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-trixie AS go

# The digest pins the distribution, so that a change of its packages comes as a pull request (Dependabot) that CI tests.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS deps
RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates \
	&& rm -rf /var/lib/apt/lists/*

FROM deps AS test
RUN apt-get update \
	&& apt-get install -y --no-install-recommends gcc libc6-dev \
	&& rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local
# The plugin's go.mod replaces the root module with ../.., so the build uses the root module of the same commit.
WORKDIR /src/plugins/my-billing-neon
COPY go.mod go.sum /src/
COPY plugins/my-billing-neon/go.mod plugins/my-billing-neon/go.sum ./
RUN go mod download
COPY gen /src/gen
COPY internal /src/internal
COPY plugins/my-billing-neon ./
CMD ["go", "test", "-race", "-count=1", "./..."]

FROM test AS build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/my-billing-neon .

FROM deps AS runtime
COPY --from=build /out/my-billing-neon /usr/local/bin/my-billing-neon
USER nobody
EXPOSE 8080
ENTRYPOINT ["my-billing-neon"]
CMD ["-address", "http://:8080"]
