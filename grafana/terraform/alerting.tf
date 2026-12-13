###############################################################################
# GosSIP alerting: the folder, the selector, and one grafana_rule_group per
# group of ../rules/gossip-rules.yaml.
#
# The rules are data: ../rules/gossip-rules.yaml holds every rule, the Go tests
# (../grafana_test.go) check it against the metric table and against
# deploy/prometheus/gossip-alerts.yml, and this file only turns it into
# resources. Each expression carries the token __SEL__ (and the host rules
# __NODE__), replaced here.
#
# Labels on every alert (../README.md, "Labels"):
#
#   severity    critical | warning
#   deployment  templated from service_name:
#               -Staging -> staging, -Dedicated -> dedicated, else production
#   service     "gossip"
#   component   the rule group
#
# Routing is in routing.tf, created only with var.manage_routing.
#
# Each rule is an instant query (refId A) feeding a threshold expression
# (refId B), the shape the consumer's module uses.
###############################################################################

resource "grafana_folder" "gossip" {
  uid                          = var.folder_uid
  title                        = var.folder_title
  prevent_destroy_if_not_empty = true
}

locals {
  # Every GosSIP selector carries this, and only GosSIP's deployments match it.
  selector = "service_name=~\"${var.gossip_service_name_regex}\""

  # Which deployment an alert instance belongs to, templated from its
  # service_name at evaluation time; identical to the consumer's template, so
  # one notification policy routes both. Pinned by TestDeploymentTemplatePinned;
  # change it only with the policy. Every rule keeps service_name through its
  # aggregation (TestRulesShape). Host rules have no service_name: unknown.
  deployment_label = "{{ if match \"-Staging$\" $labels.service_name }}staging{{ else if match \"-Dedicated$\" $labels.service_name }}dedicated{{ else if $labels.service_name }}production{{ else }}unknown{{ end }}"

  rules_file = yamldecode(file("${path.module}/../rules/gossip-rules.yaml"))

  # Every rule in one shape (optional fields resolved), host rules only when
  # enabled, tokens replaced.
  rules = [
    for r in local.rules_file.rules : {
      uid           = r.uid
      name          = r.name
      group         = r.group
      expr          = replace(replace(r.expr, "__SEL__", local.selector), "__NODE__", var.node_selector)
      op            = r.op
      threshold     = r.threshold
      pending       = r["for"]
      severity      = r.severity
      no_data_state = r.no_data_state
      summary       = r.summary
      description   = r.description
      runbook_url   = "${var.docs_base_url}${r.runbook}"
    } if var.host_rules_enabled || !try(r.host, false)
  ]

  rule_groups = { for r in local.rules : r.group => r... }
}

resource "grafana_rule_group" "gossip" {
  for_each = local.rule_groups

  name             = each.key
  folder_uid       = grafana_folder.gossip.uid
  interval_seconds = var.alert_eval_interval_seconds

  dynamic "rule" {
    for_each = each.value

    content {
      name           = rule.value.name
      uid            = rule.value.uid
      condition      = "B"
      for            = rule.value.pending
      no_data_state  = rule.value.no_data_state
      exec_err_state = "Error"

      # refId A: the instant query.
      data {
        ref_id         = "A"
        datasource_uid = var.prometheus_datasource_uid

        relative_time_range {
          from = 600
          to   = 0
        }

        model = jsonencode({
          refId         = "A"
          datasource    = { type = "prometheus", uid = var.prometheus_datasource_uid }
          expr          = rule.value.expr
          instant       = true
          range         = false
          intervalMs    = 1000
          maxDataPoints = 43200
        })
      }

      # refId B: the threshold on A; this is the alert condition.
      data {
        ref_id         = "B"
        datasource_uid = "__expr__"

        relative_time_range {
          from = 0
          to   = 0
        }

        model = jsonencode({
          refId      = "B"
          type       = "threshold"
          datasource = { type = "__expr__", uid = "__expr__" }
          expression = "A"
          conditions = [{
            type      = "query"
            evaluator = { type = rule.value.op, params = [rule.value.threshold] }
            operator  = { type = "and" }
            query     = { params = [] }
            reducer   = { type = "last", params = [] }
          }]
        })
      }

      labels = {
        severity   = rule.value.severity
        deployment = local.deployment_label
        service    = "gossip"
        component  = each.key
      }

      annotations = {
        summary       = rule.value.summary
        description   = rule.value.description
        runbook_url   = rule.value.runbook_url
        dashboard_url = "${var.grafana_public_url}/d/gossip-overview/?orgId=1{{ if $labels.service_name }}&var-service_name={{ $labels.service_name }}{{ end }}"
      }
    }
  }
}
