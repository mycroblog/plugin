# my-billing-cloudflare

A billing plugin for [mycroblog/my](https://github.com/mycroblog/my) that imports the billable usage of a pay-as-you-go
[Cloudflare](https://www.cloudflare.com) account into the instance's costs. It does what the server's
`billing_sources = cloudflare` does, for one account per process, with conditions of its own: behind
[my-billing-mux](../my-billing-mux), several accounts are imported side by side.

## What it imports

The plugin reads the account's billable usage
([`GET /accounts/{account_id}/billable-usage`](https://developers.cloudflare.com/api/resources/billing/subresources/usage/methods/get_account_usage_v1/),
Version 1, through [cloudflare-go](https://github.com/cloudflare/cloudflare-go)): the usage charges of its
pay-as-you-go products, such as R2, Workers, and D1, one record per metric, zone, and day. It sums the records by
product (`ServiceFamilyName`) into UTC calendar months: one line per month and product, as usage, in the account's
billing currency, under the provider `Cloudflare` (`-provider`). Usage within a free allowance is imported too, at 0.

| Product (`ServiceFamilyName`) | Category |
|---|---|
| Workers, Durable Objects, Queues, Workers AI, Browser Rendering | compute |
| R2, Workers KV (KV), Images, Stream | storage |
| D1, Hyperdrive | database |
| Argo (Argo Smart Routing), Load Balancing, Spectrum | network |
| Any other | other |

Cloudflare publishes no list of the products; a record without one is summed under its `ServiceName`.

### What it does not import

The billable usage holds usage charges alone. Plans and add-ons with a fixed fee (Pro, Business, Workers Paid, and the
like), taxes, and credits are not in it, so the lines are only the usage part of the invoice. Add the fixed fees as costs
of your own in the server, or from another plugin behind my-billing-mux.

Only an account billed pay-as-you-go has this data: an Enterprise contract account is not covered, and fails with
`OUTCOME_NOT_ENABLED`.

### Conditions

The conditions apply to each record, and all of them must hold. Each takes comma-separated names, any of which matches,
without regard to case. Cloudflare's API filters nothing itself: the plugin reads every record and keeps those that
match.

| Flag | Keeps the records whose |
|---|---|
| `-products R2,Workers` | `ServiceFamilyName` (the dashboard's "Product family") is one of these |
| `-exclude-products Argo` | `ServiceFamilyName` is none of these |
| `-services "R2 Data Storage"` | `ServiceName` (the dashboard's "Product", the metric) is one of these |
| `-exclude-services "Workers CPU ms"` | `ServiceName` is none of these |
| `-zones example.com,023e105f4ecef8ad9ca31a8372d0c353` | `ZoneId` or `ZoneName` is one of these; usage of no zone, such as R2's, is then left out |

A name with a comma cannot be given. The names are those of the dashboard's Billable Usage page (Manage Account →
Billing → Billable Usage), or of the API's records.

`-cost` chooses the cost field of each record, read from the answer's JSON as it is, unrounded:

| `-cost` | The API reference says |
|---|---|
| `ContractedCost` (default) | The cost for the charge period in the billing currency. |
| `BilledCost` | The amount invoiced; pay-as-you-go is billed directly by Cloudflare, so it equals `ContractedCost`. |
| `EffectiveCost` | The amortized cost; pay-as-you-go has no upfront commitments, so it equals `ContractedCost`. |
| `ListCost` | The cost at list prices, before discounts; pay-as-you-go has none, so it equals `ContractedCost`. |

### Billing cycles and final months

- Cloudflare bills in cycles that start on the same day of every month, the day of the account's first purchase, in
  UTC (a cycle that would start on the 31st starts on the last day of a shorter month). The plugin reads the account's
  subscriptions ([`/billable-usage/info`](https://developers.cloudflare.com/api/resources/billing/subresources/usage/methods/get_account_usage_info_v1/))
  and asks for each cycle that overlaps the months, from its first day, which the API needs in the range. Each daily
  record goes to the calendar month of its day, so a month's lines are the charges of its own days, not of one invoice.
- The months are UTC months. Set `plugin_billing_location = "UTC"` to have the server ask for the same months.
- A month is an estimate up to the last day with data, and final `-final-after` (48 hours) after the cycle that holds its
  last day ends, or once the next month is over, whichever comes first. Cloudflare's data runs a day or so behind.
- When two subscriptions' cycles overlap (a subscription replaced by another), a record that two requests answer counts
  once. A cancelled subscription's cycles are read up to its end.

## Quick start

In the Cloudflare dashboard, open the account, and note its account ID on the account's overview (32 hexadecimal
digits). Under Manage Account → Account API Tokens (or My Profile → API Tokens), create a custom token with the single
permission **Account → Billing → Read**, for this account only.

Give the plugin a token of its own: it reads `CLOUDFLARE_BILLING_API_TOKEN` or `-api-token-file`, and never
`CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_API_KEY`, `CLOUDFLARE_BASE_URL`, or the other `CLOUDFLARE_*` variables of Wrangler,
Terraform, and cloudflare-go, so that a token that can edit DNS or Workers is not picked up by mistake.

Run the plugin with Docker, on a Unix socket that the server can reach:

```sh
docker run -d --name my-billing-cloudflare \
  -v /run/my:/run/my \
  -v /etc/my/cloudflare-billing-token:/run/secrets/cloudflare-billing-token:ro \
  ghcr.io/mycroblog/my-billing-cloudflare:0.1 \
  -address unix:///run/my/billing.sock -socket-mode 0660 \
  -api-token-file /run/secrets/cloudflare-billing-token -account-id 023e105f4ecef8ad9ca31a8372d0c353
```

Point the server at it, and restart the server:

```toml
billing_sources = "plugin"
plugin_billing_address = "unix:///run/my/billing.sock"
plugin_billing_location = "UTC"
plugin_billing_provider = "Cloudflare"
```

Check that the server and the plugin understand each other, and that the plugin reads Cloudflare:

```sh
my plugin test --kind probe unix:///run/my/billing.sock
my plugin test --kind billing unix:///run/my/billing.sock
my plugin test --kind billing --billed unix:///run/my/billing.sock
```

The last one fetches from Cloudflare.

### Two accounts, behind my-billing-mux

my-billing-mux fails two lines of one provider, month, service, and charge type, so two accounts must be told apart:
either by provider (`-provider`), each account a total of its own, or by service (`-service-suffix`), one provider
whose services stay apart. Run one process per account:

```sh
my-billing-cloudflare -address unix:///run/my/billing-cloudflare-prod.sock -socket-mode 0660 \
  -api-token-file /etc/my/cloudflare-prod-token -account-id 023e105f4ecef8ad9ca31a8372d0c353 \
  -provider "Cloudflare prod"
my-billing-cloudflare -address unix:///run/my/billing-cloudflare-staging.sock -socket-mode 0660 \
  -api-token-file /etc/my/cloudflare-staging-token -account-id 9a7806061c88ada191ed06f989cc3dac \
  -provider "Cloudflare staging" -products R2,Workers
```

(or keep `-provider Cloudflare` on both, and give them `-service-suffix " (prod)"` and `-service-suffix " (staging)"`:
`R2 (prod)` and `R2 (staging)`), and give my-billing-mux both:

```json
{
  "upstreams": [
    {"provider": "Cloudflare prod", "address": "unix:///run/my/billing-cloudflare-prod.sock"},
    {"provider": "Cloudflare staging", "address": "unix:///run/my/billing-cloudflare-staging.sock"}
  ]
}
```

### On Cloud Run

Cloud Run's front end terminates TLS and forwards the request over plain HTTP to the container, and the server of my
sends no Google ID token, so Cloud Run's IAM cannot tell the server from anyone else. Run the plugin as a service of its
own that allows unauthenticated requests, and let the token keep others out:

```sh
my-billing-cloudflare -address http://:8080 -behind-tls-proxy -token-file /secrets/token/value \
  -api-token-file /secrets/cloudflare-billing-token/value -account-id 023e105f4ecef8ad9ca31a8372d0c353
```

and point the server at its URL, with the same token in `plugin_billing_token`:

```toml
plugin_billing_address = "https://my-billing-cloudflare-123456789012.asia-southeast1.run.app"
```

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-billing-cloudflare
sudoedit /etc/default/my-billing-cloudflare       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-billing-cloudflare
sudo usermod -aG my-billing-cloudflare <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-billing-cloudflare`, on the socket
`unix:///run/my-billing-cloudflare/plugin.sock`, which the members of the group `my-billing-cloudflare` may connect to.
It does not start on install, and an upgrade restarts it if it runs. Its account and token are
`CLOUDFLARE_BILLING_ACCOUNT_ID` and `CLOUDFLARE_BILLING_API_TOKEN` in `/etc/default/my-billing-cloudflare`, which only
root reads. The package runs one account; for a second, run a second unit of your own with another `EnvironmentFile`.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-api-token-file` | `CLOUDFLARE_BILLING_API_TOKEN` | File holding an API token of the account with Billing Read. Without it, the token is read from the environment variable `CLOUDFLARE_BILLING_API_TOKEN`. |
| `-account-id` | `CLOUDFLARE_BILLING_ACCOUNT_ID` | The ID of the Cloudflare account: 32 lowercase hexadecimal digits. |
| `-products`, `-exclude-products` | (all) | Comma-separated products (`ServiceFamilyName`) to import, or to leave out. |
| `-services`, `-exclude-services` | (all) | Comma-separated services (`ServiceName`) to import, or to leave out. |
| `-zones` | (all) | Comma-separated zones, by `ZoneId` or `ZoneName`, to import; usage of no zone is then left out. |
| `-cost` | `ContractedCost` | The cost field of the records: `ContractedCost`, `BilledCost`, `EffectiveCost`, or `ListCost`. |
| `-provider` | `Cloudflare` | The provider of every line, at most 100 characters; empty leaves it to the server's `plugin_billing_provider`. |
| `-service-suffix` | | Appended to the name of every line's service, such as `" (prod)"`. |
| `-final-after` | `48h` | How long after a billing cycle ends a month whose last day it holds is final. |
| `-request-timeout` | `30s` | Timeout of each request to Cloudflare. |
| `-api-url` | `https://api.cloudflare.com/client/v4/` | Base URL of Cloudflare's API. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

Without an API token or an account, the plugin starts and answers every fetch with `OUTCOME_PERMISSION`, so that
`my plugin test` without `--billed` can check it. A wrong `-account-id`, `-cost`, or `-provider` fails the start.

## Requests and failures

Cloudflare does not bill its API. Still, each call counts as a request against `max_requests`: one for the
subscriptions, and one for each billing cycle it reads, so up to four for two months with one subscription. The plugin
never makes more than `max_requests`, and never retries: the server retries throttling and unavailability itself. The
API allows 1,200 requests every five minutes per user, shared with the dashboard and the user's other tokens.

| Outcome | When |
|---|---|
| `OUTCOME_OK` | The lines follow. |
| `OUTCOME_REQUEST_CAP` | `max_requests` is 0, or the cycles need more requests. |
| `OUTCOME_PERMISSION` | No API token or account; an invalid token (400 with code 9106, or 401); or a token without Billing Read, or of another account (403). |
| `OUTCOME_NOT_ENABLED` | The account's billable usage is not covered: an Enterprise contract, or no pay-as-you-go subscription. |
| `OUTCOME_NOT_FOUND` | Cloudflare answered 404. |
| `OUTCOME_THROTTLED` | Cloudflare limits the requests (429). The server retries. |
| `OUTCOME_INVALID_RESPONSE` | Cloudflare's answer is not usable: not JSON, a record over more than one day, without a cost or a product, two currencies, any other 4xx, or a redirect. |
| `OUTCOME_UNAVAILABLE` | Cloudflare did not answer, or failed (5xx). The server retries. |

The reason of a failure is in the plugin's log; the log never carries the API token.

## License

[MIT](../../LICENSE).
