# my-billing-aws

A billing plugin for [mycroblog/my](https://github.com/mycroblog/my) that imports the costs of an AWS account from
Cost Explorer. The server's own adapter (`billing_sources = aws`) imports one account with one kind of filter; this
plugin imports one account per process, with any conditions Cost Explorer takes, so that several accounts can be imported
side by side behind [my-billing-mux](../my-billing-mux).

## What it imports

The plugin calls [`GetCostAndUsage`](https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_GetCostAndUsage.html)
of Cost Explorer, at `us-east-1` (`ce.us-east-1.amazonaws.com`), as the server's adapter does: `MONTHLY`, from the first day
of the oldest month asked for through today, grouped by `SERVICE` and `RECORD_TYPE`, in one `-metric`.

One line per month, service, and charge type, in the unit Cost Explorer answers (USD), under the provider `-provider`
(`AWS`). The record types make the charge types, and several record types of one charge type are summed:

| Record types | Charge type |
|---|---|
| `Usage`, `DiscountedUsage`, `SavingsPlanCoveredUsage` | usage |
| `Credit` | credit |
| `Refund` | refund |
| `Tax` | tax |
| `Support`, `Support fee` | support |
| `RIFee`, `Fee`, `Recurring reservation fee`, `Upfront reservation fee`, `SavingsPlanRecurringFee`, `SavingsPlanUpfrontFee` | fee |
| any other, such as `SavingsPlanNegation`, `BundledDiscount` | other |

The category of a line is that of its service (Amazon S3 is storage, Amazon RDS database, AWS Lambda compute, Amazon
Route 53 domain, Amazon SES email, and so on, as the server's adapter has them), other for a service it does not know,
and other for taxes.

### Months, estimates, and final months

- Cost Explorer's periods are UTC dates, so the plugin's months are UTC months. Set `plugin_billing_location = "UTC"`
  to have the server ask for the same months.
- A month is final once Cost Explorer no longer marks it `Estimated`. Until then it is an estimate from its first day
  through yesterday (UTC), the last day with data.
- A month to come has no lines, and costs no request.

### Metrics

`-metric` is one cost metric of `GetCostAndUsage` in money:

| `-metric` | The cost |
|---|---|
| `NetUnblendedCost` (default) | after the discounts (Savings Plans, reserved instances, negotiated prices): the closest to the invoice |
| `UnblendedCost` | before the discounts, which come as lines of their own |
| `NetAmortizedCost`, `AmortizedCost` | with the upfront and monthly reservation fees spread over the period, after and before the discounts |
| `BlendedCost` | at the average rates of the consolidated billing family |
| `BilledCost`, `ContractedCost`, `ListCost`, `PublicEquivalentBilledCost`, `PublicOnDemandCost` | the cost analytics metrics, as the columns of CUR 2.0 define them |

The cost analytics metrics have values from November 2026 on: a month before fails with `OUTCOME_NOT_FOUND`, and no
request. `UsageQuantity` and `NormalizedUsageAmount` are not money, and `EstimatedContractedCost` goes only with a
filter on an AI usage type group: none of them is accepted. Cost Explorer and the invoice may differ a little; the
invoice is right.

### Which costs

Every condition below is ANDed into the request's `Filter`. Without any, the plugin imports every cost the credentials
see: those of the account, or of every member account from the management account of an organization.

| Flag | Condition |
|---|---|
| `-linked-accounts 111111111111,222222222222` | the member accounts (`LINKED_ACCOUNT`) |
| `-tags app=my` | the cost allocation tag `app` with the value `my`; `-tags team=web,api` with either; repeat the flag for several tags, all of which must match |
| `-regions us-east-1,global` | the regions (`REGION`) |
| `-cost-categories Env=prod` | the cost category `Env` with the value `prod`; values and repetition as `-tags` |
| `-services 'AWS Lambda,Amazon Simple Storage Service'` | the services (`SERVICE`), as Cost Explorer names them |
| `-filter-file filter.json` | an [`Expression`](https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_Expression.html) of the API |
| `-billing-view-arn arn:aws:billing::123456789012:billingview/custom-1a2b3c4d` | the costs of a billing view, custom or primary, in place of the account's own |

A tag is that of an activated cost allocation tag, without the `user:` prefix; see the server's
[billing import](https://github.com/mycroblog/my/blob/main/docs/operations/billing-import.md) for how to activate one.
Taxes, support, and some credits carry no tag, and fall out of a tag filter.

`-filter-file` holds one Expression in the JSON of the API, with its keys (`And`, `Or`, `Not`, `Dimensions`, `Tags`,
`CostCategories`, `ProductAttributes`, and theirs: `Key`, `Values`, `MatchOptions`). Such as the costs of the tag
`env=prod`, or of the costs without the tag `env`, but those of the member account 333333333333:

```json
{
  "And": [
    {"Or": [
      {"Tags": {"Key": "env", "Values": ["prod"]}},
      {"Tags": {"Key": "env", "MatchOptions": ["ABSENT"]}}
    ]},
    {"Not": {"Dimensions": {"Key": "LINKED_ACCOUNT", "Values": ["333333333333"]}}}
  ]
}
```

An unknown key fails the start, and so does what Cost Explorer would refuse, as its API reference says: an Expression
of more than one operator, a dimension it does not filter on (`LINKED_ACCOUNT_NAME`, `SERVICE_CODE`, …), a match option
it does not take (`Dimensions`: `EQUALS`, `CASE_SENSITIVE`; the others: also `ABSENT`), `ABSENT` with `Values`, a
`Key` without `Values`, and a `SERVICE` filter inside `Not`, or in only some branches of an `Or`.

### Leaving costs out

Cost Explorer refuses a `SERVICE` filter inside `Not`, so the plugin leaves services out itself, from the groups of the
answer:

| Flag | Left out |
|---|---|
| `-exclude-services 'Tax,AWS Support (Business)'` | the groups of these services, as Cost Explorer names them |
| `-exclude-record-types Credit,Tax` | the groups of these record types, in any case |

To leave out anything else, such as a region or a tag, use `Not` in `-filter-file`.

## Requests and caps

Cost Explorer bills **$0.01 per request**, each page of an answer being one. A small account needs one request a day.
The server sends `max_requests` = 2147483647, no cap, so the plugin keeps caps of its own, as the server's adapter does:

- `-max-requests-per-day` (4) and `-max-requests-per-month` (120, $1.20), per UTC day and month, besides `max_requests`.
  0 forbids every request.
- Each request is set aside before it is sent, under a lock, so that fetches at the same time cannot exceed the caps
  together; it counts even when it fails. A cap reached is `OUTCOME_REQUEST_CAP`, and the plugin logs which.
- With `-state-file`, the counts outlive a restart: a JSON file, rewritten atomically (a temporary file renamed over it)
  before each request, which the plugin creates. Without it, they are counted in memory, and a restart forgets them.
  One file belongs to one process: give each process its own. A state file that cannot be written sends no request,
  and answers `OUTCOME_UNAVAILABLE`.
- The SDK does not retry: a retry would be a request the caps did not count. The server retries a throttled or
  unavailable fetch itself, and each retry counts.

## Credentials

The plugin starts without credentials, and answers every billed fetch with `OUTCOME_PERMISSION` until it has them, so
that `my plugin test` without `--billed` can check it. They are retrieved before a request is set aside, so missing or
refused credentials cost no request.

- **The SDK's default chain**: the environment (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`), the
  shared files (`AWS_PROFILE`), an ECS task role, or an EC2 instance role.
- **`-role-arn` (with `-role-external-id`)**: `AssumeRole` of the role with the default chain's credentials, for an account
  that reads another's costs.
- **`-role-arn` with `-web-identity google`**: `AssumeRoleWithWebIdentity` with the Google ID token of the instance (Cloud
  Run), as the server's `billing_aws_role_arn`: no AWS key at all.

### IAM policy

The role or user that calls Cost Explorer needs `ce:GetCostAndUsage`:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": "ce:GetCostAndUsage", "Resource": "*"}
  ]
}
```

With `-billing-view-arn`, the resource may be the billing view, `arn:aws:billing::123456789012:billingview/custom-1a2b3c4d`.

With `-role-arn`, the credentials of the default chain need `sts:AssumeRole` of the role:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": "sts:AssumeRole", "Resource": "arn:aws:iam::123456789012:role/my-billing"}
  ]
}
```

and the role trusts them, with the external ID if you give one:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"AWS": "arn:aws:iam::999999999999:user/my-billing"},
      "Action": "sts:AssumeRole",
      "Condition": {"StringEquals": {"sts:ExternalId": "my-billing-prod"}}
    }
  ]
}
```

With `-web-identity google`, the role trusts the service account of the Cloud Run service, and the audience of its
token is the role's ARN:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"Federated": "accounts.google.com"},
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": {
          "accounts.google.com:aud": "<uniqueId of the service account>",
          "accounts.google.com:oaud": "arn:aws:iam::123456789012:role/my-billing"
        }
      }
    }
  ]
}
```

`gcloud iam service-accounts describe <email> --format='value(uniqueId)'` gives the `uniqueId`. Cost Explorer must be
enabled in the account, and a member account of an organization needs "Linked Account Access" in the management
account's Cost Explorer preferences.

## Quick start

Run the plugin with Docker, on a Unix socket that the server can reach, with the access key of an IAM user that has
the policy above, and a volume for the state file:

```sh
docker run -d --name my-billing-aws \
  -v /run/my:/run/my -v my-billing-aws:/var/lib/my-billing-aws \
  --env-file /etc/my/aws.env \
  ghcr.io/mycroblog/my-billing-aws:0.1 \
  -address unix:///run/my/billing.sock -socket-mode 0660 \
  -state-file /var/lib/my-billing-aws/state.json
```

The image runs as `nobody`: the volume must be writable by it (`docker run --rm -v my-billing-aws:/v debian chown
65534 /v` once). Point the server at it, and restart the server:

```toml
billing_sources = "plugin"
plugin_billing_address = "unix:///run/my/billing.sock"
plugin_billing_location = "UTC"
plugin_billing_provider = "AWS"
```

Check that the server and the plugin understand each other, and that the plugin reads Cost Explorer:

```sh
my plugin test --kind probe unix:///run/my/billing.sock
my plugin test --kind billing unix:///run/my/billing.sock
my plugin test --kind billing --billed unix:///run/my/billing.sock
```

The last one calls Cost Explorer, and costs $0.01 or more.

### Several accounts, with my-billing-mux

Two processes, one per account, behind [my-billing-mux](../my-billing-mux). my-billing-mux fails two lines of one
provider, month, service, and charge type, so the accounts must be kept apart: either by provider, with separate
totals,

```sh
my-billing-aws -address unix:///run/my/billing-aws-prod.sock -provider 'AWS prod' \
  -role-arn arn:aws:iam::111111111111:role/my-billing -state-file /var/lib/my-billing-aws/prod.json
my-billing-aws -address unix:///run/my/billing-aws-staging.sock -provider 'AWS staging' \
  -role-arn arn:aws:iam::222222222222:role/my-billing -state-file /var/lib/my-billing-aws/staging.json
```

or under one provider, whose services stay apart: `-service-suffix ' (prod)'` and `-service-suffix ' (staging)'`, such
as `Amazon Simple Storage Service (prod)`. Two member accounts read from the management account are two processes with
`-linked-accounts 111111111111` and `-linked-accounts 222222222222`. Then the configuration of my-billing-mux:

```json
{
  "upstreams": [
    {"provider": "AWS prod", "address": "unix:///run/my/billing-aws-prod.sock"},
    {"provider": "AWS staging", "address": "unix:///run/my/billing-aws-staging.sock"}
  ]
}
```

Each process has its own caps and state file, so two accounts may make twice the requests of one.

### On Cloud Run

Cloud Run's front end terminates TLS and forwards the request over plain HTTP to the container, and the server of my
sends no Google ID token, so Cloud Run's IAM cannot tell the server from anyone else. Run the plugin as a service of its
own that allows unauthenticated requests, and let the token keep others out. Its credentials are the role of
`-web-identity google`:

```sh
my-billing-aws -address http://:8080 -behind-tls-proxy -token-file /secrets/token/value \
  -role-arn arn:aws:iam::123456789012:role/my-billing -web-identity google
```

and point the server at its URL, with the same token in `plugin_billing_token`:

```toml
plugin_billing_address = "https://my-billing-aws-123456789012.asia-southeast1.run.app"
```

A Cloud Run instance has no lasting disk: without `-state-file` on a mounted volume, the caps are counted per instance,
and start again with each. Keep `max-instances` at 1, and the caps low.

## Debian and Ubuntu package

On Debian 13 (trixie), Ubuntu 24.04 (noble), and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-billing-aws
sudoedit /etc/default/my-billing-aws       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-billing-aws
sudo usermod -aG my-billing-aws <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-billing-aws`, on the socket `unix:///run/my-billing-aws/plugin.sock`, which
the members of the group `my-billing-aws` may connect to. It does not start on install, and an upgrade restarts it if
it runs. Its credentials are `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` in `/etc/default/my-billing-aws`, which
only root reads, or the instance role on EC2. Its state file is `/var/lib/my-billing-aws/state.json`.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-metric` | `NetUnblendedCost` | The cost metric; see [Metrics](#metrics). |
| `-linked-accounts` | (all) | Comma-separated 12-digit IDs of the member accounts to import. |
| `-tags` | | `key=value[,value…]`: a cost allocation tag with one of the values. Repeatable; all must match. |
| `-regions` | (all) | Comma-separated regions to import. |
| `-cost-categories` | | `name=value[,value…]`: a cost category with one of the values. Repeatable; all must match. |
| `-services` | (all) | Comma-separated services to import, as Cost Explorer names them. |
| `-filter-file` | | JSON file of a Cost Explorer Expression, ANDed with the flags above. |
| `-exclude-services` | | Comma-separated services to leave out. |
| `-exclude-record-types` | | Comma-separated record types to leave out, such as `Credit,Tax`. |
| `-billing-view-arn` | | ARN of a billing view to read, in place of the account's own costs. |
| `-role-arn` | | ARN of an IAM role to assume. |
| `-role-external-id` | | External ID of `-role-arn`'s `AssumeRole`. |
| `-web-identity` | | `google`: assume `-role-arn` with the Google ID token of the instance. |
| `-provider` | `AWS` | The provider of every line, at most 100 characters. |
| `-service-suffix` | | Appended to every service, such as ` (prod)`, at most 50 characters. |
| `-max-requests-per-day` | `4` | Requests to Cost Explorer per UTC day, at most. |
| `-max-requests-per-month` | `120` | Requests to Cost Explorer per UTC month, at most. |
| `-state-file` | (in memory) | JSON file that counts the requests across restarts. |
| `-request-timeout` | `30s` | Timeout of each request to AWS. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. |

A flag that is wrong (a metric, an account ID, a condition, the filter file, the state file) fails the start.

## Failures

| Outcome | When |
|---|---|
| `OUTCOME_OK` | The lines follow. |
| `OUTCOME_REQUEST_CAP` | `max_requests` is 0, the pages need more requests, or the daily or monthly cap is reached. |
| `OUTCOME_PERMISSION` | No credentials, or AWS refused them: `AccessDeniedException`, an invalid or expired key, a role that cannot be assumed. |
| `OUTCOME_NOT_ENABLED` | `DataUnavailableException`: Cost Explorer is not enabled, or Linked Account Access is off. Also `OptInRequired`, and `BillingViewHealthStatusException` (the billing view is not `HEALTHY`). |
| `OUTCOME_NOT_FOUND` | `BillExpirationException` (Cost Explorer no longer has the period), `ResourceNotFoundException` (no such billing view), or a cost analytics metric before November 2026. |
| `OUTCOME_THROTTLED` | `LimitExceededException`, `ThrottlingException`. The server retries. |
| `OUTCOME_INVALID_RESPONSE` | Cost Explorer refused the request (`ValidationException`: check the conditions), or its answer is not usable. |
| `OUTCOME_UNAVAILABLE` | AWS did not answer, or failed (5xx), or the state file cannot be written. The server retries. |

Retrying cannot fix a failure other than throttled and unavailable, so the server records it, and its next daily import
tries again. The reason of a failure is in the plugin's log; the log never carries the credentials.

## License

[MIT](../../LICENSE).
