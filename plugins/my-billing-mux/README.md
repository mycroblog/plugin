# my-billing-mux

A billing plugin for [mycroblog/my](https://github.com/mycroblog/my) that returns the lines of several billing plugins
as one. The server has one `plugin` billing source; put this plugin there, and the plugins of each provider behind it.

```
my ──▶ my-billing-mux ─┬─▶ my-billing-neon      (Neon)
                       ├─▶ a plugin for Hetzner (Hetzner)
                       └─▶ ...
```

## What it returns

The server asks for one or two months; the plugin asks every upstream for the same months and returns their lines
together, in the order of the configuration.

- **All or none.** When one upstream fails, the call fails, with no line: the server then keeps the costs it imported
  before. Were the plugin to answer `OUTCOME_OK` with the lines of the others, the server would take the failing
  upstream's costs as gone.
- **Providers.** A line that names no provider takes the `provider` of its upstream, so that each upstream's lines show
  under a name of their own, and not all under `plugin_billing_provider`. A line that names one keeps it.
- **Two lines of one provider, month, service, and charge type**, from one upstream or two, fail the call with
  `OUTCOME_INVALID_RESPONSE`, as the server would. Give two upstreams different providers.
- **Requests and bytes billed** are the sums of the upstreams', failing ones included, never more than `max_requests`.

### Requests and order

| `max_requests` | The upstreams are called |
|---|---|
| `0` | Not at all: `OUTCOME_REQUEST_CAP`. |
| `2147483647` (no cap: what the server sends) | All at once, each with no cap. |
| Any other | One after the other, in the order of the configuration, each with what the earlier ones left. Once it is spent, `OUTCOME_REQUEST_CAP`; after a failure, the rest are not called. |

### Which failure

When several upstreams fail, the plugin answers the failure of the first one, in the order of the configuration, that
the server does not retry. Only when every failure is one the server retries (`OUTCOME_THROTTLED`,
`OUTCOME_UNAVAILABLE`) does it answer the first of those: retrying cannot fix the others, and would bill every upstream
again.

| From an upstream | The plugin's outcome |
|---|---|
| An error of the call (no answer, a Connect error, a timeout) | `OUTCOME_UNAVAILABLE` |
| `OUTCOME_UNSPECIFIED`, or an outcome the protocol does not have | `OUTCOME_INVALID_RESPONSE` |
| More billed requests than it was allowed | `OUTCOME_INVALID_RESPONSE`, with the requests counted as its allowance |
| Any other failure | The same |

The plugin logs each failing upstream with its provider and address.

### Months and time

- The plugin passes the months on as the server sends them, so every upstream cuts them in the server's
  `plugin_billing_location`. Upstreams that cut months in different time zones (such as my-billing-neon, in UTC) do not
  mix well: choose the time zone they agree on.
- The server's `plugin_billing_timeout` (2 minutes by default) bounds the whole call, and the plugin passes what is left
  of it to each upstream. With a cap, the upstreams run one after the other, and their times add up.

## Quick start

Run the upstream plugins, each on its own Unix socket, then write the configuration:

```json
{
  "upstreams": [
    {"provider": "Neon", "address": "unix:///run/my/billing-neon.sock"},
    {"provider": "Hetzner", "address": "https://billing-hetzner.internal:8443", "token_file": "/run/secrets/hetzner-token", "ca_file": "/etc/my/ca.pem"}
  ]
}
```

Run the plugin with Docker, on the socket the server reaches:

```sh
docker run -d --name my-billing-mux \
  -v /run/my:/run/my \
  -v /etc/my/billing-mux.json:/etc/my-billing-mux/config.json:ro \
  ghcr.io/mycroblog/my-billing-mux:0.1 \
  -address unix:///run/my/billing.sock -socket-mode 0660 \
  -config-file /etc/my-billing-mux/config.json
```

Point the server at it, and restart the server:

```toml
billing_sources = "plugin"
plugin_billing_address = "unix:///run/my/billing.sock"
plugin_billing_location = "UTC"
plugin_billing_provider = "Billing plugins"
```

`plugin_billing_provider` now names the source on the billing imports page and in the audit log; the totals show each
upstream's provider.

Check that the server and the plugin understand each other, and that every upstream answers:

```sh
my plugin test --kind probe unix:///run/my/billing.sock
my plugin test --kind billing unix:///run/my/billing.sock
my plugin test --kind billing --billed unix:///run/my/billing.sock
```

The last one fetches from every upstream, and so from their providers.

## Configuration

`-config-file` is a JSON object with `upstreams`, at least one. An unknown key fails the start.

| Key | Default | Description |
|---|---|---|
| `provider` | (required) | The provider of the upstream's lines that name none: at most 100 characters, without control characters. |
| `address` | (required) | Where the upstream listens: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `protocol` | `connect` | `connect` (Connect with protobuf), `json` (Connect with JSON), or `grpc`. |
| `token_file` | | File holding the bearer token the upstream wants (its `-token-file`). Over `unix://` and `https://` only. |
| `ca_file` | (the system's) | CA of the upstream's certificate, over `https://`. |
| `cert_file`, `key_file` | | Client certificate and key, for an upstream that requires mutual TLS (its `-tls-client-ca-file`). |

An upstream on Cloud Run, behind its front end that terminates TLS, is an `https://` address with its `token_file`.

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-billing-mux
sudoedit /etc/default/my-billing-mux       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-billing-mux
sudo usermod -aG my-billing-mux <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-billing-mux`, on the socket `unix:///run/my-billing-mux/plugin.sock`, which the
members of the group `my-billing-mux` may connect to. It does not start on install, and an upgrade restarts it if it
runs. Its upstreams are the JSON file that `MY_BILLING_MUX_CONFIG` names in `/etc/default/my-billing-mux`.
`/usr/share/doc/my-billing-mux/config.example.json` has the socket of my-billing-neon on the same host, which needs the
plugin's user in its group: `sudo usermod -aG my-billing-neon my-billing-mux`.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-config-file` | `MY_BILLING_MUX_CONFIG` | JSON file of the upstreams. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

Without a configuration, the plugin starts and answers every fetch with `OUTCOME_NOT_ENABLED`, so that
`my plugin test` without `--billed` can check it.
