# my-billing-gcp

A billing plugin for [mycroblog/my](https://github.com/mycroblog/my) that imports the costs of a Google Cloud billing
account into the instance's costs, as the server's `billing_sources = gcp` does, with more ways to choose them. One
process imports one billing account; behind [my-billing-mux](../my-billing-mux), several processes import several.

## What it imports

Google Cloud has no API of actual costs. The plugin reads them in one of two ways (`-method`):

- **`bigquery`** (the default): it sums the [Cloud Billing export to
  BigQuery](https://cloud.google.com/billing/docs/how-to/export-data-bigquery) with one
  [`jobs.query`](https://cloud.google.com/bigquery/docs/reference/rest/v2/jobs/query) per fetch. The table is the
  standard usage cost export (`gcp_billing_export_v1_<BILLING_ACCOUNT_ID>`) or the detailed one
  (`gcp_billing_export_resource_v1_<BILLING_ACCOUNT_ID>`), which has the same columns and more.
- **`budget`**: it reads the [programmatic
  notifications](https://cloud.google.com/billing/docs/how-to/budgets-programmatic-notifications) of monthly budgets
  from a Pub/Sub pull subscription: an estimated total per budget and month, for when the export cannot be set up.

### From the export

One line per invoice month (`invoice.month`), service (`service.description`), and charge type, in the billing
account's currency, under the provider `-provider` (`Google Cloud`):

| `cost_type` of the export | Charge type |
|---|---|
| `regular` | usage |
| `tax` | tax |
| `adjustment`, `rounding error` | adjustment |
| any other | other |
| the credits (`credits[]` of the rows) | credit, one line per service (see `-credits`) |

The amounts are sums of `cost` and `credits.amount` as `NUMERIC`, unrounded. The export's corrections, rows that
cancel earlier ones, are in the sums. A line whose sum is 0 is left out. The category comes from the service, as in the
server: Compute Engine, Cloud Run, and the like are compute; Cloud SQL, AlloyDB, Spanner, Firestore, and Memorystore
are database; and so on. A tax and an unknown service are other.

### From budget notifications

One line per budget and month: the service is the budget's display name (with `-service-suffix`), the charge type
usage, the category other, and the amount the latest notification's `costAmount`, which counts the credits as the
budget is set to. The budget's scope (projects, services, labels, credits) chooses the costs: the filters of the export
do not apply. Each budget must be **monthly**, and two budgets of one billing account must not share a display name.

The notifications are cumulative, come several times a day, and may come twice or out of order. A fetch pulls until
a pull brings nothing new, and takes for each budget and month the notification published last. It acknowledges the
notifications that a later one replaces and those of months before the ones asked for, and hands the latest of each
month asked for back to the subscription, so that the next fetch reads it again. Keep the subscription's messages
**at least 14 days (31 recommended)**, and set it never to expire: a month whose notifications expired has no line,
and the server then takes its cost as gone. Send nothing else to the topic: a message that is not a budget
notification fails the fetch with `OUTCOME_INVALID_RESPONSE`, and is acknowledged so that the next fetch goes on.

### Months, estimates, and final months

- **The months are Google's invoice months, cut in US Pacific time** (`America/Los_Angeles`, with daylight saving
  time). A budget's periods start at midnight in Pacific time too.
- Google Cloud marks no month as closed. As the server does, a month is **final from the 5th of the next month**
  (Pacific time), and until then an estimate from its first day to the day of its last usage (`usage_end_time`) or, for
  a budget, of its latest notification.
- Alone, set `plugin_billing_location = "America/Los_Angeles"`, so that the server asks for the months as Google cuts
  them. Behind my-billing-mux with plugins that cut UTC months (my-billing-neon), the mux passes the server's months
  to every plugin, and each cuts them in its own time zone: this plugin still returns Pacific invoice months. They
  differ only in the hours between midnight UTC and midnight in Los Angeles at the turn of a month: while the server's
  new month has not begun in Los Angeles, this plugin returns no line of it, which is right (nothing is billed yet),
  and the previous month as Google cuts it. Choose the location the other plugins need, usually `UTC`.

## Choosing the costs (`-method bigquery`)

By default every cost of the table's billing account. The filters are ANDed; each value is a query parameter, never
part of the SQL.

| Flag | Keeps the rows |
|---|---|
| `-projects app-prod,app-db` | of these projects (`project.id`) |
| `-labels app=my`, repeatable | that carry each of these labels (`labels`, the resources' labels) |
| `-services "Cloud Run"`, repeatable | of these services, by name (`service.description`) or ID (`service.id`, such as `6F81-5844-456A`, Compute Engine) |
| `-exclude-services Support`, repeatable | of any service but these, by name or ID |
| `-locations asia-northeast1,us` | of these regions (`location.region`), or multi-regions and `global` (`location.location`, for the usage that has no region) |

Costs of the invoice, such as taxes, may carry no project, label, or location, and fall out of such a filter.

### A condition of your own: `-where`, `-where-file`

`-where` (or `-where-file`, a file that holds it) is a boolean expression of
[GoogleSQL](https://cloud.google.com/bigquery/docs/reference/standard-sql/query-syntax) over the columns of the
export, ANDed with the others inside parentheses:

```sh
-where "sku.description LIKE '%GPU%' AND cost_type != 'tax'"
```

It is your own SQL, on your own table, with the plugin's credentials: the plugin puts it in the query as it is, and
does not check it. Write it as you would in the BigQuery console, without a `;` (the plugin refuses one, so that the
condition stays part of the one `SELECT`, even inside a string). A `--` comment ends with its line. A condition that
BigQuery refuses fails the fetch with `OUTCOME_INVALID_RESPONSE`, and its message is in the plugin's log; check it
first with `bq query --dry_run`. It is read once at the start: restart the plugin after changing the file. The
condition counts towards `-max-bytes-billed`: a column it reads is scanned.

### Credits: `-credits`, `-exclude-credit-types`

| `-credits` | The credits of the rows (`credits[]`) |
|---|---|
| `separate` (default) | One credit line per month and service, as the server does. |
| `net` | In the line of their row: the usage of a service is net of its credits. A line that nets to 0 is left out. |
| `exclude` | Left out: the amounts are before credits. The query does not read `credits`. |

`-exclude-credit-types PROMOTION,FREE_TIER` leaves out the credits of these `credits.type`, in `separate` and `net`.
The types of the export are `COMMITTED_USAGE_DISCOUNT`, `COMMITTED_USAGE_DISCOUNT_DOLLAR_BASE`, `DISCOUNT`,
`FEE_UTILIZATION_OFFSET`, `FREE_TIER`, `PROMOTION`, `RESELLER_MARGIN`, `SUBSCRIPTION_BENEFIT`, and
`SUSTAINED_USAGE_DISCOUNT`. A credit without a type is kept.

## Setting up

### The export (`-method bigquery`)

1. In a project of the billing account, create a BigQuery dataset, such as `billing_export`, in a multi-region (`US` or
   `EU`, which backfills the current and the previous month). Set no expiration on its tables.
2. In the console, under *Billing > Billing export > BigQuery export*, enable *Standard usage cost* (or *Detailed usage
   cost*) into the dataset. It takes "Billing Account Costs Manager" or "Billing Account Administrator", and BigQuery
   User on the project.
3. After a few hours, the table `gcp_billing_export_v1_<BILLING_ACCOUNT_ID>` appears (the hyphens of the ID become
   `_`): give it to `-table` as `<project>.billing_export.gcp_billing_export_v1_<BILLING_ACCOUNT_ID>`.

Give the plugin's service account:

| Role | On | For |
|---|---|---|
| `roles/bigquery.jobUser` | the project of `-query-project` (the table's by default) | `bigquery.jobs.create`; this project pays for the bytes |
| `roles/bigquery.dataViewer` | the export's dataset | `bigquery.tables.getData` |

```sh
gcloud projects add-iam-policy-binding <query project> \
  --member=serviceAccount:<service account> --role=roles/bigquery.jobUser
bq add-iam-policy-binding --member=serviceAccount:<service account> \
  --role=roles/bigquery.dataViewer <project>:billing_export
```

BigQuery bills the bytes a query scans (10 MB at least). Each query carries `maximumBytesBilled` (`-max-bytes-billed`,
1 GiB): a query that would scan more is not run, not billed, and fails with `OUTCOME_BYTES_CAP`. A small account scans
well within the free 1 TiB a month. The server shows the bytes billed on its billing imports page.

### The budget (`-method budget`)

1. Create a topic and a pull subscription that only the plugin reads:

   ```sh
   gcloud pubsub topics create billing-budget --project=<project>
   gcloud pubsub subscriptions create my-billing-budget --project=<project> \
     --topic=billing-budget --ack-deadline=60 \
     --message-retention-duration=31d --expiration-period=never
   ```

2. In the console, under *Billing > Budgets & alerts*, create a **monthly** budget of the scope to import, and under
   *Manage notifications* connect the topic.
3. Give the plugin's service account `roles/pubsub.subscriber` on the subscription, and run the plugin with
   `-method budget -budget-subscription projects/<project>/subscriptions/my-billing-budget`.

### Credentials

[Application Default Credentials](https://cloud.google.com/docs/authentication/application-default-credentials): the
service account of Cloud Run or Compute Engine, or a file in `GOOGLE_APPLICATION_CREDENTIALS` (a service account key,
or a credential configuration of Workload Identity Federation, such as one of AWS). The plugin looks for them on the
first fetch that calls Google, and again on each fetch until it finds them: without them, it starts, and every such
fetch answers `OUTCOME_PERMISSION`.

## Quick start

```sh
docker run -d --name my-billing-gcp \
  -v /run/my:/run/my \
  -v /etc/my/gcp-key.json:/run/secrets/gcp-key.json:ro \
  -e GOOGLE_APPLICATION_CREDENTIALS=/run/secrets/gcp-key.json \
  ghcr.io/mycroblog/my-billing-gcp:0.1 \
  -address unix:///run/my/billing.sock -socket-mode 0660 \
  -table my-project.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01
```

Point the server at it, and restart the server:

```toml
billing_sources = "plugin"
plugin_billing_address = "unix:///run/my/billing.sock"
plugin_billing_location = "America/Los_Angeles"
plugin_billing_provider = "Google Cloud"
```

Check that the server and the plugin understand each other, and that the plugin reads the export:

```sh
my plugin test --kind probe unix:///run/my/billing.sock
my plugin test --kind billing unix:///run/my/billing.sock
my plugin test --kind billing --billed unix:///run/my/billing.sock
```

The last one runs a query, which BigQuery bills.

### Two billing accounts, behind my-billing-mux

my-billing-mux fails two lines of one provider, month, service, and charge type, so two accounts must keep their
lines apart: with `-provider`, as two providers with separate totals, or with `-service-suffix`, as one provider whose
services stay apart.

```sh
my-billing-gcp -address unix:///run/my/billing-gcp-prod.sock -socket-mode 0660 \
  -table prod-billing.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01 \
  -provider "Google Cloud prod"
my-billing-gcp -address unix:///run/my/billing-gcp-staging.sock -socket-mode 0660 \
  -table staging-billing.billing_export.gcp_billing_export_v1_0FEDCB_A98765_43210F \
  -provider "Google Cloud staging" -credits net -exclude-credit-types PROMOTION
```

(or `-service-suffix " (prod)"` and `-service-suffix " (staging)"`, with the same provider), and in the configuration of
my-billing-mux:

```json
{
  "upstreams": [
    {"provider": "Google Cloud prod", "address": "unix:///run/my/billing-gcp-prod.sock"},
    {"provider": "Google Cloud staging", "address": "unix:///run/my/billing-gcp-staging.sock"}
  ]
}
```

The lines name their provider, so the mux's `provider` serves its log. The two exports may also be one table: the
export of one billing account, kept apart with `-projects` or `-labels` instead.

### On Cloud Run

Cloud Run's front end terminates TLS and forwards the request over plain HTTP to the container, and the server of my
sends no Google ID token, so Cloud Run's IAM cannot tell the server from anyone else. Run the plugin as a service of its
own that allows unauthenticated requests, with its own service account, and let the token keep others out:

```sh
my-billing-gcp -address http://:8080 -behind-tls-proxy -token-file /secrets/token/value \
  -table my-project.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01
```

and point the server at its URL, with the same token in `plugin_billing_token`.

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-billing-gcp
sudoedit /etc/default/my-billing-gcp       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-billing-gcp
sudo usermod -aG my-billing-gcp <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-billing-gcp`, on the socket `unix:///run/my-billing-gcp/plugin.sock`, which
the members of the group `my-billing-gcp` may connect to. It does not start on install, and an upgrade restarts it if
it runs. Its credentials are the file of `GOOGLE_APPLICATION_CREDENTIALS` in `/etc/default/my-billing-gcp`, which only
root reads; the file itself must be readable by the user `my-billing-gcp`, outside `/home`.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-method` | `bigquery` | `bigquery` (the export) or `budget` (the notifications of budgets). |
| `-table` | | `bigquery`: the export's table, `project.dataset.table`. Without it, every fetch answers `OUTCOME_PERMISSION`. |
| `-query-project` | (the table's) | `bigquery`: the project that runs the query and pays for its bytes. |
| `-max-bytes-billed` | `1073741824` (1 GiB) | `bigquery`: the most bytes a query may bill. |
| `-projects` | | `bigquery`: comma-separated project IDs to import. |
| `-labels` | | `bigquery`: a label `key=value` each row must carry; repeat it for more. |
| `-services`, `-exclude-services` | | `bigquery`: a service to keep, or to leave out, by name or ID; repeat them for more. |
| `-locations` | | `bigquery`: comma-separated regions, multi-regions, or `global` to import. |
| `-where`, `-where-file` | | `bigquery`: a condition of your own in GoogleSQL, or a file that holds it. |
| `-credits` | `separate` | `bigquery`: `separate`, `net`, or `exclude`. |
| `-exclude-credit-types` | | `bigquery`: comma-separated `credits.type` to leave out. |
| `-budget-subscription` | | `budget`: the pull subscription, `projects/<project>/subscriptions/<subscription>`. Without it, every fetch answers `OUTCOME_PERMISSION`. |
| `-provider` | `Google Cloud` | The provider of every line, at most 100 characters. |
| `-service-suffix` | | Appended to the name of every service, such as ` (prod)`. |
| `-max-requests-per-fetch` | `20` | The most billed calls of a fetch, below the server's `max_requests`; `0` for the server's alone. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

A flag of the other method fails the start.

## Requests and failures

`bigquery`: the `jobs.query` is a request, and so is each call that waits for its job (`jobs.getQueryResults`, up to
10 times 20 seconds), reads the job's bytes billed (`jobs.get`, when the query took longer than `jobs.query` waits), or
reads a page of its results: usually one in all. `budget`: each `Pull` is a request, usually two (one with the
messages, one empty); the acknowledgements are not counted. The plugin never makes more than `max_requests` nor
`-max-requests-per-fetch`, and does not retry: a call that fails ends the fetch, and the server retries what it may.

| Outcome | `bigquery` | `budget` |
|---|---|---|
| `OUTCOME_OK` | The lines follow. | The lines follow. |
| `OUTCOME_REQUEST_CAP` | `max_requests` is 0, or the calls need more. | The same. |
| `OUTCOME_PERMISSION` | No table, no credentials, or 401 / 403 (`accessDenied`): check the roles. | No subscription, no credentials, `PERMISSION_DENIED`, `UNAUTHENTICATED`. |
| `OUTCOME_NOT_ENABLED` | The BigQuery API or billing of the query project is off (`accessNotConfigured`, `billingNotEnabled`, `projectDisabled`). | The Pub/Sub API is off (`SERVICE_DISABLED`). |
| `OUTCOME_NOT_FOUND` | The dataset or table does not exist (404). | The subscription does not exist, or expired. |
| `OUTCOME_THROTTLED` | 429, `rateLimitExceeded`, `quotaExceeded`. The server retries. | `RESOURCE_EXHAUSTED`. The server retries. |
| `OUTCOME_BYTES_CAP` | The query would scan more than `-max-bytes-billed` (`bytesBilledLimitExceeded`). | |
| `OUTCOME_INVALID_RESPONSE` | Any other 400, such as a `-where` that BigQuery refuses, a table that is not the export, a month of two currencies. | A message that is not a budget notification, a budget that is not monthly, two budgets of one name. |
| `OUTCOME_UNAVAILABLE` | 5xx, `backendError`, `jobBackendError`, a job that does not complete, the network. The server retries. | `UNAVAILABLE`, `INTERNAL`, the network. The server retries. |

The reason of a failure is in the plugin's log, with BigQuery's or Pub/Sub's message.

## License

[MIT](../../LICENSE).
