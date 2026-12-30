# mycroblog/plugin

Official plugins of [mycroblog/my](https://github.com/mycroblog/my). See [Plugins](https://mycroblog.dev/next/plugins/overview/) for what a plugin is and how the server connects to one.

| Plugin | Kind | Implements |
|---|---|---|
| [my-media-imagemagick](plugins/my-media-imagemagick) | `media_image` | `MediaService.Process` and `Placeholder` with ImageMagick |
| [my-media-libvips](plugins/my-media-libvips) | `media_image` | `MediaService.Process` and `Placeholder` with libvips |
| [my-media-ffmpeg](plugins/my-media-ffmpeg) | `media_video`, `media_audio` | `MediaService.Remux` with ffmpeg, converting HEVC videos to H.264, and `Frame`, the posters of remote videos |
| [my-billing-neon](plugins/my-billing-neon) | `billing` | `BillingService.Fetch` with the consumption of a Neon organization |
| [my-billing-gcp](plugins/my-billing-gcp) | `billing` | `BillingService.Fetch` with the costs of a Google Cloud billing account, from its export to BigQuery or its budgets |
| [my-billing-cloudflare](plugins/my-billing-cloudflare) | `billing` | `BillingService.Fetch` with the billable usage of a pay-as-you-go Cloudflare account |
| [my-billing-aws](plugins/my-billing-aws) | `billing` | `BillingService.Fetch` with the costs of an AWS account, from Cost Explorer |
| [my-billing-mux](plugins/my-billing-mux) | `billing` | `BillingService.Fetch` with the lines of several billing plugins together |
| [my-exchange-rate-frankfurter](plugins/my-exchange-rate-frankfurter) | `exchange_rate` | `ExchangeRateService.GetRates` with the rates of Frankfurter, a blend of central banks' reference rates |
| [my-exchange-rate-currencyfreaks](plugins/my-exchange-rate-currencyfreaks) | `exchange_rate` | `ExchangeRateService.GetRates` with the rates of CurrencyFreaks, of an API key or of its keyless Open Rates |

Each plugin is a container image, `ghcr.io/mycroblog/<plugin>`, and a Debian package for Debian 13 (trixie), Ubuntu
24.04 (noble), and Ubuntu 26.04 (resolute), from the apt repository at <https://plugins.mycroblog.dev>, which says how
to add it (the media plugins are not on noble, whose ImageMagick, FFmpeg, and libvips are too old for them). Each
plugin's README says how to run it and what it does. Every plugin also serves the probe kind, so
`my plugin test --kind probe <address>` checks it before anything else.

## Layout

```
.
├── go.mod            # github.com/mycroblog/plugin: the code the plugins share
├── buf.gen.yaml      # generates gen/ from the .proto files of mycroblog/my at a pinned ref
├── gen/              # generated code of the plugin protocol (do not edit)
├── internal/
│   ├── server/       # listener (unix://, http://, https://), HTTP/2, mutual TLS, bearer token, shutdown
│   ├── probe/        # the probe kind
│   ├── media/        # the shared half of the media kinds
│   └── exchange_rate/  # the shared half of the exchange_rate kind
├── plugins/          # one Go module per plugin, each with its own dependencies, Dockerfile, plugin.yaml, and deb/
├── deb/              # the Debian packages and their apt repository: build, check, publish (see below)
├── scripts/          # lint, vet, tidy, generate
└── tools/            # the CI's tools and buf, kept in a module of their own so their dependencies stay out of the root
```

The root module stays small on purpose: a dependency one plugin needs goes in that plugin's `go.mod`, not the root's.
Each plugin's `go.mod` requires the root module and replaces it with `../..`, so a plugin always builds with the root
module of the same commit, and a change to both lands in one pull request. Every module builds on its own
(`GOWORK=off`); the repository has no `go.work`, though you may make one of your own (`go work init . ./plugins/*`), which
git ignores.

## Development

Go is pinned in `.tool-versions`.

```sh
GOWORK=off go test ./...                                # the root module
(cd plugins/my-media-ffmpeg && GOWORK=off go test ./...) # a plugin; its integration tests need its tools, or its image
./scripts/lint.sh                                       # everything CI checks statically; needs libvips-dev (cgo)
./scripts/tidy.sh                                       # tidy every module, after changing a dependency
```

### Static checks

```sh
./scripts/vet.sh
```

It runs `go vet` and [depcheck](tools/depcheck) over every module. depcheck keeps the imports between the packages of
this repository in their direction, because CI decides what to test from the import graph:

- the root module does not import `plugins/`, and a plugin does not import another plugin;
- `internal/server`, the transport, imports no protocol package;
- `internal/<kind>` imports, of `gen/`, only its own kind, and no other `internal/` package but the shared ones;
- `gen/` imports only `gen/`, and nothing outside `tools/` imports `tools/`;
- an `internal/` package is either of a protocol kind or listed as shared in depcheck, named by what it does.

### Debian packages

A plugin with `plugins/<plugin>/deb/nfpm.yaml` is also a Debian package, for the suites of its `deb/suites`, with a
systemd unit, a system user (sysusers.d), and its configuration in `/etc/default/<plugin>`. Its binary is that of its
image; a plugin that links a library of its suite (`deb/Dockerfile`: my-media-libvips) is built in each suite instead.

```sh
./deb/package.sh my-media-ffmpeg 0.0.0-dev my-media-ffmpeg out   # the packages, of the image my-media-ffmpeg
./deb/check.sh my-media-ffmpeg out [./my]                         # installed from a repository of their own, run by
                                                                  # their unit, in each suite; with my, the contract too
```

CI runs both for each plugin it tests. A release publishes the packages, and `mycroblog-archive-keyring`, the keys
(`deb/keyring/`), to the apt repository in Cloudflare R2 (`deb/upload.sh`): the repository is its signed `InRelease`
and `Packages` files, which each publish adds to, and every version stays. The keys change in a pull request, with a
new version of the keyring, before the signing key does: `deb/publish.sh` refuses a signing key that the keyring lacks.

### Regenerating the protocol code

```sh
./scripts/generate.sh
```

To follow the protocol, bump `ref` in `buf.gen.yaml` and regenerate: a release tag, or a commit of mycroblog/my's main
when a plugin needs a change that is not released yet. CI runs `my plugin test` of the same ref: for a tag, the `my` the
release attaches (from v0.1.0-rc.12 on), after checking its checksum and provenance; for a commit, built from it.

### Running a plugin

```sh
go run ./plugins/my-media-imagemagick -address http://127.0.0.1:8080
```

Flags: `-address` (`unix:///path`, `http://host:port`, `https://host:port`), `-tls-cert-file`, `-tls-key-file`, `-tls-client-ca-file` (mutual TLS), `-token-file` (bearer token; unix:// and https:// only, or http:// with `-behind-tls-proxy` behind a proxy that terminates TLS), `-shutdown-timeout`.

### Container images and integration tests

Each plugin's Dockerfile has three stages: `deps`, what the plugin runs with; `test`, `deps` with Go; and `runtime`,
`deps` with the plugin, the default. The integration tests run in `test`, so they see the packages and the configuration
production runs with, and fail rather than skip when a tool is missing (`MY_PLUGIN_REQUIRE_TOOLS`). Build from the
repository root:

```sh
docker run --rm "$(docker build -q --target test -f plugins/my-media-imagemagick/Dockerfile .)"
docker build -f plugins/my-media-imagemagick/Dockerfile -t my-media-imagemagick .
docker run --rm -p 8080:8080 my-media-imagemagick
```

### Contract tests

`plugins/<name>/plugin.yaml` declares the kinds a plugin serves, and the cases of the contract that fail because of
mycroblog/my, each with its issue there. [contract](tools/contract) runs `my plugin test`, of the version
`buf.gen.yaml` pins, against the plugin's image for probe and each kind, over a Unix socket, over a Unix socket with gRPC,
and over plain TCP where the kind allows it. It fails on a failing case plugin.yaml does not list, and on a listed one
that passes or no longer runs.

```sh
gh release download v0.5.3 -R mycroblog/my -p 'my_*_linux_amd64.tar.gz' -O - | tar -xz my  # or build it
GOWORK=off go run -C tools ./cmd/contract -root .. -plugin my-media-imagemagick -image my-media-imagemagick -my ./my
```

## Adding a plugin

1. Create `plugins/my-<kind>-<implementation>/` with a `go.mod` whose module path is
   `github.com/mycroblog/plugin/plugins/my-<kind>-<implementation>`, which requires `github.com/mycroblog/plugin` and
   replaces it with `../..`, like the existing plugins.
2. Write `main.go`, a `Dockerfile` with the stages `deps`, `test`, and `runtime`, and a `plugin.yaml`.

CI and Dependabot pick the plugin up by themselves, and CI tests it alone: `./scripts/lint.sh` says what is missing.

## Releases

Each plugin is released on its own, as its container image, `ghcr.io/mycroblog/<name>`, for linux/amd64 and
linux/arm64. Its `go.mod` replaces the root module with `../..`, so it builds from a checkout of this repository, not
with `go install …@version`. There are no GitHub releases: the images are the release.

Releases go through one pull request, from `release/plugins`, that the [release pull request
workflow](.github/workflows/release-pr.yml) keeps up to date with main. It lists each plugin whose image changed since
its last release, with its next version, and writes that version to the plugin's `CHANGELOG.md`, with the commits that
reach its image. Merging it tags each version on main, `plugins/<name>/v<version>`, as the release App.

- **What needs a release**: a change to the plugin's image. That is its own files, but its tests, its Markdown and
  `plugin.yaml`; the code of the root module it builds; the modules of its build; `.dockerignore`; and `.tool-versions`.
  A change to tests, to CI, or to `tools/` and `scripts/` releases nothing. A plugin never released is released at
  `0.1.0`.
- **The next version**, from the [Conventional Commits](https://www.conventionalcommits.org/) that reach the image: a
  breaking change (`feat!:`, or a `BREAKING CHANGE:` footer) moves the major version, a `feat` the minor version, and
  anything else the patch version. Before 1.0.0, a breaking change moves the minor version, as a `feat` does. After a
  pre-release, the next version is its release: a fix after `0.2.0-rc.1` is `0.2.0`.
- **Another version**, such as a pre-release or 1.0.0: edit the first heading of the plugin's `CHANGELOG.md` in the
  pull request, such as `## 0.2.0-rc.1 (2026-11-27)`. To leave a plugin out, revert its `CHANGELOG.md` there. Each push
  to main makes the pull request again, which drops such edits, so make them just before merging.

The last release of a plugin is its highest tag, and a version at the top of a `CHANGELOG.md` with no tag yet is tagged
on the next push to main, whoever wrote it there. To see what the pull request would hold:

```sh
GOWORK=off go run -C tools ./cmd/release plan -root ..
```

The tags `plugins/*/v*` are protected by a ruleset: only the release App, and administrators, may create them. An
administrator may still tag a commit of main by hand, as the workflow does.

The [release workflow](.github/workflows/release.yml) runs the plugin's integration tests on each architecture, pushes
the images, joins them into one index, and attests its provenance. It refuses a tag on a commit that is not on main, and
a version that is already published: a published version never changes.

| Tag of the commit | Tags of the image |
|---|---|
| `plugins/<name>/v0.1.2` | `0.1.2`, `0.1` |
| `plugins/<name>/v1.2.3` | `1.2.3`, `1.2`, `1` |
| `plugins/<name>/v0.2.0-rc.1` | `0.2.0-rc.1` only |

There is no `latest`: a plugin speaks the protocol of the version of mycroblog/my that `buf.gen.yaml` pins, so a
deployment names the version it runs. Each image carries that version in its label `dev.mycroblog.plugin.protocol`.

Check an image before you run it:

```sh
gh attestation verify oci://ghcr.io/mycroblog/my-media-ffmpeg:0.1.0 -R mycroblog/plugin
```

## License

[MIT](LICENSE). The protocol definitions in `gen/` are generated from mycroblog/my, also under the MIT License.
