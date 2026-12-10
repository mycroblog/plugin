# my-exchange-rate-frankfurter

An exchange_rate plugin for [mycroblog/my](https://github.com/mycroblog/my) that supplies the rates that convert the
instance's costs and income to its base currency (`finance_base_currency`), from [Frankfurter](https://frankfurter.dev):
a free, open-source API with no key, which blends the reference rates of about a hundred central banks and other
official institutions.

## What it answers

For each currency the server asks for, the plugin asks Frankfurter's API, version 2, for the rate of the pair in the
direction the server wants it: [`GET /v2/rate/{currency}/{base}`](https://frankfurter.dev/docs/), such as
`/v2/rate/USD/JPY` for how many yen one dollar is worth. It asks for one currency at a time, up to four at once, because
Frankfurter fails a request of several currencies when it does not know one of them, and because a pair asked in its own
direction keeps the digits Frankfurter rounds it to (5 significant digits up to 1, 4 decimals up to 20, and so on: see
its [methodology](https://frankfurter.dev/methodology/)), instead of the inverse of a rounded rate.

- **The rate** is Frankfurter's, with at most 12 decimals, as the server takes it.
- **The date** is that of Frankfurter's rate, which may be before the day of the call: a provider publishes on its
  business days, and Frankfurter carries a rate forward for up to 14 days.
- **A currency Frankfurter does not know** (it answers 404 or 422), such as XTS, gets no rate, and the call still
  succeeds: the server asks again the next UTC day. The plugin logs Frankfurter's message for it.
- **The provider** the server shows next to the rates is `Frankfurter`, linked to its methodology page
  (`-provider-name`, `-provider-url`).

By default the rates are Frankfurter's blend of every provider. `-providers` takes the rates of some providers or
datasets alone, as Frankfurter's `providers` parameter does, such as `-providers ECB` for the euro reference rates of the
European Central Bank; [Frankfurter's providers](https://frankfurter.dev/providers/) lists their keys. Name the provider
then, such as `-provider-name "European Central Bank" -provider-url https://frankfurter.dev/providers/ecb/`. A key
Frankfurter does not know makes every currency get no rate, which the log shows.

The rates are reference rates for bookkeeping, not those of a trade, and Frankfurter gives them as they are, without
warranty. Its [terms](https://frankfurter.dev/license/) allow commercial use, and ask for no attribution beyond the
provider the server shows.

## Quick start

Run the plugin with Docker, on a Unix socket that the server can reach:

```sh
docker run -d --name my-exchange-rate-frankfurter \
  -v /run/my:/run/my \
  ghcr.io/mycroblog/my-exchange-rate-frankfurter:0.1 \
  -address unix:///run/my/exchange-rate.sock -socket-mode 0660
```

Point the server at it, and restart the server:

```toml
exchange_rates = "plugin"
plugin_exchange_rate_address = "unix:///run/my/exchange-rate.sock"
```

Check that the server and the plugin understand each other, and that the plugin reads Frankfurter:

```sh
my plugin test --kind probe unix:///run/my/exchange-rate.sock
my plugin test --kind exchange_rate unix:///run/my/exchange-rate.sock
```

The second asks Frankfurter for the rates of EUR and JPY to USD; compare them with
[Frankfurter's](https://frankfurter.dev).

### A Frankfurter of your own

Frankfurter [can be self-hosted](https://frankfurter.dev/deploy/). Point `-api-url` at its version 2, such as
`-api-url http://frankfurter:8080/v2/`.

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository
of the plugins (<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-exchange-rate-frankfurter
sudoedit /etc/default/my-exchange-rate-frankfurter       # its flags, in ARGS
sudo systemctl enable --now my-exchange-rate-frankfurter
sudo usermod -aG my-exchange-rate-frankfurter <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-exchange-rate-frankfurter`, on the socket
`unix:///run/my-exchange-rate-frankfurter/plugin.sock`, which the members of the group `my-exchange-rate-frankfurter`
may connect to. It does not start on install, and an upgrade restarts it if it runs.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-providers` | (the blend of all) | Comma-separated keys of Frankfurter's providers or datasets to take the rates from, such as `ECB` or `NBP.B`. |
| `-provider-name` | `Frankfurter` | The provider's name that the server shows next to the rates: one line, at most 100 characters. |
| `-provider-url` | `https://frankfurter.dev/methodology/` | An https page about the rates, which the server links next to them; empty links none. |
| `-request-timeout` | `10s` | Timeout of each request to Frankfurter. |
| `-api-url` | `https://api.frankfurter.dev/v2/` | Base URL of Frankfurter's API, version 2. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

A `-provider-name` or `-provider-url` that the server would refuse, or an `-api-url` that is not http or https, fails
the start.

## Failures

The plugin never retries: a failed call fails, and the server asks again later. A call fails when Frankfurter does not
answer, answers any status but 200, 404, or 422 (such as 429 or 503), or answers what is not the rate of the pair asked
for: the reason is in the plugin's log, and the call answers `unavailable`. One currency's failure fails the call, so
that the server never records the rates of a half-answered call.

Frankfurter has no key or quota, but limits abuse: a call costs one request per currency, and the server calls once a
UTC day once it has the day's rates.

## License

[MIT](../../LICENSE).
