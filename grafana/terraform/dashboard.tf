###############################################################################
# The GosSIP overview dashboard as code.
#
# The source of truth is ../dashboards/gossip-overview.json (the classic
# dashboard model, checked by TestDashboard). Its datasource variables default
# to the Grafana Cloud uids; they are swapped here for the module's variables,
# so the JSON stays importable by hand. Grafana Cloud runs the app-platform
# dashboard API, hence grafana_apps_dashboard_dashboard_v1beta1.
###############################################################################

locals {
  dashboard_raw  = file("${path.module}/../dashboards/gossip-overview.json")
  dashboard_prom = replace(local.dashboard_raw, "\"grafanacloud-prom\"", jsonencode(var.prometheus_datasource_uid))
  dashboard_loki = replace(local.dashboard_prom, "\"grafanacloud-logs\"", jsonencode(var.loki_datasource_uid))
  dashboard_json = replace(local.dashboard_loki, "\"grafanacloud-traces\"", jsonencode(var.tempo_datasource_uid))

  dashboard = jsondecode(local.dashboard_json)
}

resource "grafana_apps_dashboard_dashboard_v1beta1" "gossip_overview" {
  metadata {
    uid        = local.dashboard.uid
    folder_uid = grafana_folder.gossip.uid
  }

  spec {
    # Grafana owns id and version; leaving them in causes a perpetual diff.
    json = jsonencode({
      for k, v in local.dashboard : k => v if !contains(["id", "version"], k)
    })
  }

  options {
    overwrite        = true
    allow_ui_updates = var.allow_ui_updates
  }
}

output "dashboard_url" {
  value = grafana_apps_dashboard_dashboard_v1beta1.gossip_overview.metadata.url
}
