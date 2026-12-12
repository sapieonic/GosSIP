###############################################################################
# GosSIP alert routing, created only with var.manage_routing = true.
#
# The notification policy is a Grafana SINGLETON: applying it replaces the
# stack's whole routing tree. On a stack shared with the consumer, whose module
# already owns the policy, leave manage_routing false (the default): GosSIP's
# alerts carry the same labels as the consumer's (severity, deployment,
# service, component), so its policy routes them as they are, and a route on
# service = gossip can send them elsewhere (../README.md, "Routing").
#
# With manage_routing, every alert posts to one Slack channel through an
# incoming webhook (TF_VAR_slack_webhook_url, never committed; kept in plain
# text in the state, like every secret Terraform manages). The tree, first
# match wins:
#
#   DatasourceError     grouped by datasource, re-sent every 4 hours
#   deployment staging  re-sent daily
#   severity critical   re-sent hourly
#   (everything else)   re-sent every 4 hours
#
# The policy groups by grafana_folder, alertname and deployment, so a staging
# firing and a production firing of one rule are separate messages.
###############################################################################

resource "grafana_contact_point" "slack" {
  count = var.manage_routing ? 1 : 0

  name = var.contact_point_name

  slack {
    url = var.slack_webhook_url
  }
}

resource "grafana_notification_policy" "gossip" {
  count = var.manage_routing ? 1 : 0

  contact_point   = grafana_contact_point.slack[0].name
  group_by        = ["grafana_folder", "alertname", "deployment"]
  group_wait      = "30s"
  group_interval  = "5m"
  repeat_interval = "4h"

  # A rule whose query errors (exec_err_state = "Error") fires DatasourceError.
  policy {
    matcher {
      label = "alertname"
      match = "="
      value = "DatasourceError"
    }
    contact_point = grafana_contact_point.slack[0].name
    group_by      = ["alertname", "datasource_uid"]
  }

  policy {
    matcher {
      label = "deployment"
      match = "="
      value = "staging"
    }
    contact_point   = grafana_contact_point.slack[0].name
    repeat_interval = "1d"
  }

  policy {
    matcher {
      label = "severity"
      match = "="
      value = "critical"
    }
    contact_point   = grafana_contact_point.slack[0].name
    repeat_interval = "1h"
  }
}
