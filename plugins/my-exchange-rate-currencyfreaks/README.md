# my-exchange-rate-currencyfreaks

An exchange_rate plugin for [mycroblog/my](https://github.com/mycroblog/my) that supplies the rates that convert the
instance's costs and income to its base currency (`finance_base_currency`), from
[CurrencyFreaks](https://currencyfreaks.com): with an API key, the latest rates of its plan, updated hourly or more
often; without one, the daily rates of its keyless Open Rates.

## What it answers

The plugin makes one request per call, for the rates of every currency to USD:

- with an API key, [`GET https://api.currencyfreaks.com/v2.0/rates/latest`](https://currencyfreaks.com/documentation),
  the latest rates of the key's plan;
- without one, `GET https://open-rates.currencyfreaks.com/rates`, the daily rates of Open Rates.

It asks for every currency rather than those of the call (`symbols`), because CurrencyFreaks fails a request of a
currency it has no rate of, and it asks for them to USD, the default base, rather than to the server's base currency,
whose change needs a paid plan. It then crosses them: the rate of a currency to the base is the base's units per dollar
over the currency's, such as `160.95 / 0.8584` yen for one euro.

- **The rate** is crossed exactly and rounded to 12 decimals, as the server takes it. Rates of the API key's plan have
  more digits than those of Open Rates.
- **The date** is the UTC date of CurrencyFreaks' rates.
- **A currency CurrencyFreaks has no rate of**, such as XTS, gets no rate, and the call still succeeds: the server asks
  again the next UTC day. A base currency without a rate gets no rate at all.
- **The provider** the server shows next to the rates is `CurrencyFreaks`, linked to its site (`-provider-name`,
  `-provider-url`).

## Quick start

Sign up at [CurrencyFreaks](https://currencyfreaks.com/pricing) and copy the API key from its dashboard, or skip it for
the daily rates of Open Rates. The server asks at start and once a UTC day once it has the day's rates, so a call or a
few a day: the smallest plan's quota is plenty.

Run the plugin with Docker, on a Unix socket that the server can reach:

```sh
docker run -d --name my-exchange-rate-currencyfreaks \
  -v /run/my:/run/my \
  -v /etc/my/currencyfreaks-api-key:/run/secrets/currencyfreaks-api-key:ro \
  ghcr.io/mycroblog/my-exchange-rate-currencyfreaks:0.1 \
  -address unix:///run/my/exchange-rate.sock -socket-mode 0660 \
  -api-key-file /run/secrets/currencyfreaks-api-key
```

Point the server at it, and restart the server:

```toml
exchange_rates = "plugin"
plugin_exchange_rate_address = "unix:///run/my/exchange-rate.sock"
```

Check that the server and the plugin understand each other, and that the plugin reads CurrencyFreaks:

```sh
my plugin test --kind probe unix:///run/my/exchange-rate.sock
my plugin test --kind exchange_rate unix:///run/my/exchange-rate.sock
```

Each `--kind exchange_rate` run asks CurrencyFreaks twice, which counts against the key's quota. Compare the rates with
CurrencyFreaks'.

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository
of the plugins (<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-exchange-rate-currencyfreaks
sudoedit /etc/default/my-exchange-rate-currencyfreaks       # its flags, in ARGS, and the API key
sudo systemctl enable --now my-exchange-rate-currencyfreaks
sudo usermod -aG my-exchange-rate-currencyfreaks <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-exchange-rate-currencyfreaks`, on the socket
`unix:///run/my-exchange-rate-currencyfreaks/plugin.sock`, which the members of the group
`my-exchange-rate-currencyfreaks` may connect to. It does not start on install, and an upgrade restarts it if it runs.
Its API key is `CURRENCYFREAKS_API_KEY` in `/etc/default/my-exchange-rate-currencyfreaks`, which only root reads.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-api-key-file` | `CURRENCYFREAKS_API_KEY` | File holding the API key. Without it, the key is read from the environment variable `CURRENCYFREAKS_API_KEY`; without either, the plugin takes Open Rates. |
| `-provider-name` | `CurrencyFreaks` | The provider's name that the server shows next to the rates: one line, at most 100 characters. |
| `-provider-url` | `https://currencyfreaks.com/` | An https page about the rates, which the server links next to them; empty links none. |
| `-request-timeout` | `15s` | Timeout of each request to CurrencyFreaks. |
| `-api-url` | `https://api.currencyfreaks.com/v2.0/rates/latest` | URL of the latest rates, asked with the API key. |
| `-open-rates-url` | `https://open-rates.currencyfreaks.com/rates` | URL of Open Rates, asked without an API key. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

An empty `-api-key-file`, or a `-provider-name` or `-provider-url` that the server would refuse, fails the start.

## Failures

The plugin never retries: a failed call fails, and the server asks again later. The reason is in the plugin's log, which
never carries the API key: CurrencyFreaks takes it in the URL, so the plugin keeps the URL out of its errors and follows
no redirect.

| Code of the call | When |
|---|---|
| `unauthenticated` | No API key, or one that is invalid or inactive (CurrencyFreaks answers 400 or 401). |
| `permission_denied` | The plan does not allow the request (402), or CurrencyFreaks refuses it (403). |
| `resource_exhausted` | The plan's quota is spent (429). |
| `unavailable` | CurrencyFreaks did not answer, failed, answered a redirect, or answered what is not rates to USD with a date. |

## License

[MIT](../../LICENSE).
