# Grafana: GosSIP's alert rules and dashboard

GosSIP's Grafana Cloud alerting and dashboard, as a Terraform root module with its own state
(docs/telemetry-design.md §6). It reads what GosSIP exports over OTLP (metrics in Mimir, logs in
Loki, traces in Tempo) and shares no resource with any other Terraform. **Nothing here is applied
by CI**: CI only formats, validates and tests it.

| Path | What it is |
|---|---|
| [`terraform/`](terraform/) | The root module: the folder **GosSIP Alerts** (uid `gossip-alerts`), the rule groups, the dashboard, optional routing |
| [`terraform/alerting.tf`](terraform/alerting.tf) | The folder, the selector, the `deployment` label template, one `grafana_rule_group` per group |
| [`terraform/routing.tf`](terraform/routing.tf) | Slack contact point and notification policy, only with `manage_routing = true` |
| [`terraform/dashboard.tf`](terraform/dashboard.tf) | The dashboard (`grafana_apps_dashboard_dashboard_v1beta1`) |
| [`rules/gossip-rules.yaml`](rules/gossip-rules.yaml) | Every rule, as data: read by Terraform (`yamldecode`) and by the tests |
| [`dashboards/gossip-overview.json`](dashboards/gossip-overview.json) | The dashboard (uid `gossip-overview`, classic model) |
| [`grafana_test.go`](grafana_test.go) | The checks, part of `go test ./...` |

## Apply

```bash
cd grafana/terraform
export AWS_PROFILE=<profile>                          # the state is in S3
export GRAFANA_URL="https://<stack>.grafana.net"
export GRAFANA_AUTH="<service account token>"         # dashboards and alerting writer
cp terraform.tfvars.example terraform.tfvars          # stack_id, grafana_public_url
terraform init -backend-config="bucket=<state bucket>" -backend-config="region=<region>"
terraform plan && terraform apply
```

**State is in S3 and separate**: key `gossip/grafana/terraform.tfstate`, encrypted, with the S3
lock file (`use_lockfile`, hence Terraform 1.10+). The bucket and region are not committed; give
them at init as above (any bucket the team's Terraform state already uses). Being its own key,
this module is planned and applied on its own and never sees another module's resources, even
on a stack shared with the consumer's module. Applying needs AWS credentials for the key
(`s3:ListBucket` on the bucket; `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` on
`gossip/grafana/*`) besides the Grafana token.

The dashboard is locked in the UI unless `allow_ui_updates = true`. To change it, edit in the
UI, **Export → classic JSON**, save over `dashboards/gossip-overview.json`, run
`go test ./grafana`, and apply. Keep the uid: alert annotations link to `/d/gossip-overview`.
The JSON's datasource variables default to `grafanacloud-prom`, `grafanacloud-logs` and
`grafanacloud-traces`; Terraform swaps them for `prometheus_datasource_uid`,
`loki_datasource_uid` and `tempo_datasource_uid`.

Checks: `make grafana-check` (needs `terraform` on PATH) runs `terraform fmt -check`,
`terraform init -backend=false`, `terraform validate` and `go test ./grafana`; CI's `grafana`
job runs the same and `promtool check rules` on the rules rendered by `TestRenderPromtool`.

## Service names

GosSIP is selected by `gossip_service_name_regex`, default `gossip(-.+)?`, case-sensitive, on
`service_name` (from `OTEL_SERVICE_NAME`; docs/operations.md §13.1):

| Deployment | service name | `deployment` label |
|---|---|---|
| production | `gossip` | `production` |
| staging | `gossip-Staging` | `staging` |
| dedicated | `gossip-Dedicated` | `dedicated` |

A developer's process must use a name the regex does not select (for example `dev-gossip-<you>`):
naming it `gossip` makes it production. The dashboard's `service_name` variable has the same
regex as its All value; `TestDashboard` keeps the two equal.

Mimir promotes `service_name` and `deployment_environment` to labels and sets `instance` to the
boot id (a new one at every restart). The team's stack is confirmed to promote both (2026-12-12). So the rules group by `service_name`, never by `instance`.

## Routing

`manage_routing` is **false by default**, and stays false on the team's shared stack (product
owner decision, 2026-12-12). The notification policy is a Grafana singleton: applying
one replaces the stack's whole routing tree. On a stack shared with the consumer (magick-agency),
whose module owns the policy, GosSIP's alerts carry the same labels as the consumer's, so its
policy routes them unchanged (by `deployment` and `severity`, to its Slack channel); add a route
on `service = gossip` there to send them elsewhere.

On a stack of its own, set `manage_routing = true` and `TF_VAR_slack_webhook_url` (a secret,
never committed; kept in plain text in the state). The module then creates the contact point
`GosSIP Slack` and the policy: grouped by `grafana_folder`, `alertname`, `deployment`; 30 s wait,
5 min between updates; routes, first match wins: `DatasourceError` (grouped by datasource,
every 4 h), `deployment = staging` (daily), `severity = critical` (hourly), everything else
every 4 h. Nothing pages a phone; a critical is a message re-sent hourly.

## Labels

| Label | Value |
|---|---|
| `severity` | `critical` (Prometheus `page`) or `warning` (`warn`, `info`) |
| `deployment` | templated from `service_name`: `-Staging` → `staging`, `-Dedicated` → `dedicated`, else `production` (`unknown` without one: the host rules). The template is the consumer's, pinned by `TestDeploymentTemplatePinned` |
| `service` | `gossip` |
| `component` | the rule group |

Annotations: `summary`, `description`, `runbook_url` (docs/operations.md, via `docs_base_url`),
`dashboard_url`. A metric's own `component` label (panics, export health) is copied to
`panic_component` or `signal` so the rule label does not hide it.

## Rules

Each rule is the Grafana counterpart of one alert of
[`deploy/prometheus/gossip-alerts.yml`](../deploy/prometheus/gossip-alerts.yml) (its `source`),
with the alert's name, `for` and threshold (docs/operations.md §6 explains each). Every GosSIP
selector carries `service_name=~"<regex>"` (token `__SEL__`); groupings by `instance` became
groupings by `service_name`.

| Group | Rules | Differs from Prometheus |
|---|---|---|
| availability | `GossipNotReporting` (for `GossipDown`), `GossipUnplannedRestart`, `GossipDrainingTooLong`, `GossipFileDescriptorsNearLimit`, `GossipPanics` | no `up` over OTLP: `gossip_build_info` seen in 7 days, not in 10 min; restart = two boot ids for one `service_name` and `version` in 30 min; fds from `gossip_process_*` |
| trunks | `GossipTrunkDown`, `GossipConsumerHasNoTrunks`, `GossipTrunkCountDropped`, `GossipTrunkHealthUnknown`, `GossipRegisterFailures`, `GossipNotRegistered` | count drop is a difference (> 0), so a drop to 0 still fires |
| calls | `GossipCallsRefusedByLimits`, `GossipOutOfRTPPortsOrFileDescriptors`, `GossipDialsRefused`, `GossipCarrierFailures`, `GossipInboundOfferTimeouts`, `GossipCodecRejections`, `GossipControlAuthFailures`, `GossipUnknownSourceDropSpike` | — |
| media | `GossipRTPLoss`, `GossipRTPJitter`, `GossipMediaWebSocketDrops`, `GossipMediaWebSocketReconnectsFailing`, `GossipForeignRTP` | — |
| callbacks | `GossipCallbacksRetrying`, `GossipCallbacksDropped` | — |
| recording | `GossipRecordingUploadFailures`, `GossipRecordingsGivenUp`, `GossipSpoolBacklog`, `GossipRecordingsTruncated` | — |
| telemetry | `GossipTelemetryExportFailing`, `GossipTelemetryDropping` | new in both files (design §4) |
| host | `GossipUDPReceiveBufferErrors`, `GossipClockOffset`, `GossipSpoolDiskFilling` | node_exporter series from a host agent, selected by `node_selector`; created only with `host_rules_enabled = true` (default false) |

`== 0` and `== 1` on 0/1 gauges become `lt 1` and `gt 0`; expressions whose comparisons sit
inside an `and` keep them, with threshold `gt 0`. Every rule is refId A (instant query) → refId
B (threshold), evaluated every 60 s, no data = OK, query error = `DatasourceError`.

## Dashboard

**GosSIP — Overview** (uid `gossip-overview`). Variables: `prom`, `loki`, `tempo`, `environment`
(`deployment_environment`), `service_name`, `consumer`, `trunk`, `call_id`, `trace_id`. Every
Prometheus query carries `deployment_environment=~"$environment", service_name=~"$service_name"`,
a 1m minimum step and 5m windows (60 s export). Rows:

- **Calls**: active calls by direction; ended per minute by status and direction; answered
  share; refusals by limit; outbound final responses by code; INVITEs by result.
- **Call setup**: post-dial delay p50/p95 by trunk; answer delay p50/p95 by direction; setup to
  first audio p95; media socket connect p95 and failures; failed calls by reason.
- **Trunks**: trunk up and registration state (state timelines); OPTIONS probes by result and
  round trip p95; REGISTER failures by reason; trunks by state per consumer.
- **Capacity**: channels in use vs reserved and max per consumer; global in use vs the global
  limit; CPS refusals.
- **Media quality**: per-call loss ratio and max jitter; jitter samples; packets lost; media
  socket losses per call; frames dropped; reconnects; foreign and invalid RTP; underruns.
- **Callbacks and offers**: delivered, retried, dropped; delivery latency; attempts per
  callback; attempt latency; offer response time by outcome; offer timeouts.
- **Recordings**: uploads, failures, give-ups, truncated; upload duration; size; spool bytes
  and files.
- **Control API**: requests by route and code; latency by route; auth failures; idempotency.
- **Drain and process**: drain state; boot ids per version; last start; fds vs limit;
  goroutines; heap; panics by component.
- **Telemetry export**: exported, dropped, failures per signal; queue depth.
- **Find a call**: traces of `call_id` (TraceQL `span.call_id`), the trace of `trace_id`, the
  call's log lines as a table whose `trace_id` links to the trace (on this dashboard and in
  Explore), the trace's logs, and warnings and errors. Latency histogram panels carry exemplars,
  which link to Tempo when the stack's Prometheus datasource has exemplars configured; the
  Tempo datasource's trace-to-logs setting links spans back to Loki.

## Counting a counter's first sample

GosSIP's counters and histograms reach Mimir over OTLP with cumulative temporality, and a
series exists from its first export, which already holds that export's events. `rate()` and
`increase()` count growth after a series' first sample, so those events are never counted: a
counter that goes from nothing to 1 reads `increase() = 0`. Every series also carries the boot
id (`instance`), so each restart starts every series afresh.

- **Rules**: every rule that fires on a single event (`increase(...) > 0`) pairs it with the
  new-series guard, `((X unless X offset W) and on (service_name) group by (service_name)
  (gossip_build_info offset W)) or increase(X[W])`: a series born inside the window counts with
  its whole value, if the deployment was already reporting W ago. The Go SDK counts from process
  start, so after a restart the new boot id's series hold exactly the events since. `TestRulesShape`
  holds every `increase()` to this form.
- **Dashboard**: panels use plain `rate()`; expect a dip of one export per label set after a
  restart or a new label value. They show trends, not exact counts.
- **The stack fix**: Grafana Cloud's tenant setting `otel_created_timestamp_zero_ingestion_enabled`
  (Mimir's `-distributor.otel-created-timestamp-zero-ingestion-enabled`, experimental) writes a 0
  sample at each point's start time, after which plain `increase()` counts everything. Support
  turns it on per stack; the guard stays correct with it on.

## Tests

`go test ./grafana` (part of `make test`):

- `TestRulesUseOTLPNames`: each expression, tokens replaced, reads only metrics and labels in
  the telemetry table under their Mimir names (plus `service_name`, `deployment_environment`,
  `job`, `instance`); `node_*` only in host rules.
- `TestRulesInStepWithPrometheusFile`: each Prometheus alert has exactly one rule, severity
  mapped, same `for`, same threshold where the expression keeps its comparison, same metrics.
- `TestRulesShape`: unique `gossip-` uids (≤ 40 characters), the selector on every metric,
  groupings keep `service_name` and drop `instance`, placeholders survive the aggregation, the
  new-series guard, runbook anchors, and exactly the four rule labels in `alerting.tf`.
- `TestTerraformReadsRules`, `TestDeploymentTemplatePinned`.
- `TestDashboard`: uid, datasource variables, the All regex equals the Terraform default, every
  Prometheus query's names and labels, the `service_name` selector on every Prometheus, Loki and
  TraceQL query, 1m step and 5m windows, exemplars, and every metric added by design §3–§4 on a
  panel.
- `TestRenderPromtool`: writes the rules as a Prometheus rule file (`-args -out=<file>`) for
  `promtool check rules`.
