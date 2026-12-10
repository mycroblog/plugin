# syntax=docker/dockerfile:1
# Build from the repository root: docker build -f plugins/my-exchange-rate-currencyfreaks/Dockerfile .
#
#   deps     what the plugin runs with: the CA certificates of the API of currencyfreaks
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
WORKDIR /src/plugins/my-exchange-rate-currencyfreaks
COPY go.mod go.sum /src/
COPY plugins/my-exchange-rate-currencyfreaks/go.mod plugins/my-exchange-rate-currencyfreaks/go.sum ./
RUN go mod download
COPY gen /src/gen
COPY internal /src/internal
COPY plugins/my-exchange-rate-currencyfreaks ./
CMD ["go", "test", "-race", "-count=1", "./..."]

FROM test AS build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/my-exchange-rate-currencyfreaks .

FROM deps AS runtime
COPY --from=build /out/my-exchange-rate-currencyfreaks /usr/local/bin/my-exchange-rate-currencyfreaks
USER nobody
EXPOSE 8080
ENTRYPOINT ["my-exchange-rate-currencyfreaks"]
CMD ["-address", "http://:8080"]
