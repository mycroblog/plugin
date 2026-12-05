# my-billing-neon

A billing plugin for [mycroblog/my](https://github.com/mycroblog/my) that imports the costs of a
[Neon](https://neon.com) organization (serverless Postgres) into the instance's costs, which the server has no adapter
of.

## What it imports

Neon's API has no invoices or costs, only the consumption of each project. The plugin reads the daily consumption
of the organization's projects
([`/consumption_history/v2/projects`](https://neon.com/docs/guides/consumption-metrics)) and prices it with the rates of
the project's plan. The amounts are therefore **estimates of the invoice**, close to it but not the invoice itself:
compare them with the invoice in Neon's Console, and give your own rates (`-rates-file`) if they differ.

One line per month and service, in USD, as usage, under the provider `Neon` (from my v0.1.0-rc.15 on; an older server
shows them under `plugin_billing_provider`):

| Service | Category | Priced from |
|---|---|---|
| Neon Compute | database | `compute_unit_seconds`, per CU-hour |
| Neon Storage | database | `root_branch_bytes_month` and `child_branch_bytes_month`, per GB-month |
| Neon Instant Restore | database | `instant_restore_bytes_month`, per GB-month |
| Neon Snapshots | database | `snapshot_storage_bytes_month`, per GB-month |
| Neon Extra Branches | database | `extra_branches_month`, beyond the branches the plan includes, each day |
| Neon Public Network Transfer | network | `public_network_transfer_bytes` and `object_storage_network_transfer_bytes`, beyond the GB the plan includes per project and month |
| Neon Private Network Transfer | network | `private_network_transfer_bytes`, per GB |
| Neon Functions | compute | active and waiting capacity-hours, and invocations |
| Neon Object Storage | storage | `object_storage_bytes_month`, per GB-month |

The AI Gateway is not imported: it is paid from prepaid credits, not billed per month. A service with no cost in a
month has no line.

### Built-in rates

The published prices of the usage-based plans (neon.com/pricing, November 2026), in USD:

| | `launch` | `scale` |
|---|---|---|
| Compute, per CU-hour | 0.106 | 0.222 |
| Storage, per GB-month | 0.35 | 0.35 |
| Instant restore, per GB-month | 0.20 | 0.20 |
| Snapshots, per GB-month | 0.09 | 0.09 |
| Object storage, per GB-month | 0.023 | 0.023 |
| Public transfer, per GB, beyond | 0.10, 500 GB per project | 0.10, 500 GB per project |
| Private transfer, per GB | (not available) | 0.01 |
| Extra branch, per branch-month, beyond | 1.50, 10 per project | 1.50, 25 per project |
| Functions, active / waiting capacity-hour | 0.10 / 0.025 | 0.12 / 0.03 |
| Functions, per million invocations | 0.60 | 0.60 |

A project on another plan (Agent, Enterprise, or a legacy plan) fails the import with `OUTCOME_INVALID_RESPONSE`, and
the plugin logs the plan, until you give its rates in `-rates-file`. The file is a JSON object of plans, each with every
price; a plan of the file takes the place of the built-in one of the same name:

```json
{
  "enterprise": {
    "compute_cu_hour": "0.20",
    "storage_gb_month": "0.35",
    "instant_restore_gb_month": "0.20",
    "snapshot_gb_month": "0.09",
    "object_storage_gb_month": "0.023",
    "public_transfer_gb": "0.10",
    "public_transfer_included_gb": "500",
    "private_transfer_gb": "0.01",
    "extra_branch_month": "1.50",
    "included_branches": "25",
    "functions_active_capacity_hour": "0.12",
    "functions_waiting_capacity_hour": "0.03",
    "functions_million_invocations": "0.60"
  }
}
```

The name of a plan is the `period_plan` Neon reports. Every price is required, and an unknown key fails the start.

### Months, estimates, and final months

- Neon's daily consumption is cut at 00:00 UTC, so the plugin's months are UTC months. Set
  `plugin_billing_location = "UTC"` to have the server ask for the same months.
- A month is an estimate up to the last day with data, and final `-final-after` (48 hours) after it ends.
- The included transfer and branches are counted per calendar month. Neon counts them per billing period, which may
  start on another day, so a month near the allowance may differ a little from the invoice.
- Neon keeps daily data for 60 days: a month that starts earlier fails with `OUTCOME_NOT_FOUND`. The server asks for the
  previous month only until it is final or through the 15th, which stays within it.

## Quick start

Create an API key in Neon's Console (an organization API key, or a personal one of a member), and find the
organization's ID (`org-...`) in its settings. The consumption API is on the paid plans only.

Run the plugin with Docker, on a Unix socket that the server can reach:

```sh
docker run -d --name my-billing-neon \
  -v /run/my:/run/my \
  -v /etc/my/neon-api-key:/run/secrets/neon-api-key:ro \
  ghcr.io/mycroblog/my-billing-neon:0.1 \
  -address unix:///run/my/billing.sock -socket-mode 0660 \
  -api-key-file /run/secrets/neon-api-key -org-id org-example-12345678
```

Point the server at it, and restart the server:

```toml
billing_sources = "plugin"
plugin_billing_address = "unix:///run/my/billing.sock"
plugin_billing_location = "UTC"
plugin_billing_provider = "Neon"
```

Check that the server and the plugin understand each other, and that the plugin reads Neon:

```sh
my plugin test --kind probe unix:///run/my/billing.sock
my plugin test --kind billing unix:///run/my/billing.sock
my plugin test --kind billing --billed unix:///run/my/billing.sock
```

The last one fetches from Neon.

### On Cloud Run

Cloud Run's front end terminates TLS and forwards the request over plain HTTP to the container, and the server of my
sends no Google ID token, so Cloud Run's IAM cannot tell the server from anyone else. Run the plugin as a service of its
own that allows unauthenticated requests, and let the token keep others out:

```sh
my-billing-neon -address http://:8080 -behind-tls-proxy -token-file /secrets/token/value \
  -api-key-file /secrets/neon-api-key/value -org-id org-example-12345678
```

and point the server at its URL, with the same token in `plugin_billing_token`:

```toml
plugin_billing_address = "https://my-billing-neon-123456789012.asia-southeast1.run.app"
```

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-billing-neon
sudoedit /etc/default/my-billing-neon       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-billing-neon
sudo usermod -aG my-billing-neon <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-billing-neon`, on the socket `unix:///run/my-billing-neon/plugin.sock`, which
the members of the group `my-billing-neon` may connect to. It does not start on install, and an upgrade restarts it if
it runs. Its API key and organization are `NEON_API_KEY` and `NEON_ORG_ID` in `/etc/default/my-billing-neon`, which only
root reads.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-api-key-file` | `NEON_API_KEY` | File holding the Neon API key. Without it, the key is read from the environment variable `NEON_API_KEY`. |
| `-org-id` | `NEON_ORG_ID` | The ID of the Neon organization. |
| `-project-ids` | (all) | Comma-separated IDs of the projects to import, at most 100. |
| `-rates-file` | | JSON file of the prices of plans, beside or in place of the built-in ones. |
| `-final-after` | `48h` | How long after the end of a month (UTC) its costs are final. |
| `-request-timeout` | `30s` | Timeout of each request to Neon. |
| `-api-url` | `https://console.neon.tech/api/v2` | Base URL of Neon's API. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

Without an API key or an organization, the plugin starts and answers every fetch with `OUTCOME_PERMISSION`, so that
`my plugin test` without `--billed` can check it.

## Requests and failures

Each page of 100 projects is one request, and the plugin never makes more than `max_requests`; the server reports
them on the billing imports page. Neon allows about 50 requests a minute to its consumption API.

| Outcome | When |
|---|---|
| `OUTCOME_OK` | The lines follow. |
| `OUTCOME_REQUEST_CAP` | `max_requests` is 0, or the pages need more requests. |
| `OUTCOME_PERMISSION` | No API key or organization, or Neon refused the key (401). |
| `OUTCOME_NOT_ENABLED` | The organization's plan has no consumption API, such as Free (403). |
| `OUTCOME_NOT_FOUND` | The key's account is not a member of the organization (404), or a month is older than Neon's 60 days. |
| `OUTCOME_THROTTLED` | Neon limits the requests (429). The server retries. |
| `OUTCOME_INVALID_RESPONSE` | Neon's answer is not usable, or a project is on a plan without rates. |
| `OUTCOME_UNAVAILABLE` | Neon did not answer, or failed (5xx). The server retries. |

The reason of a failure is in the plugin's log; the log never carries the API key.

## License

[MIT](../../LICENSE).
