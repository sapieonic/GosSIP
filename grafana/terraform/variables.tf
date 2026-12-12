variable "stack_id" {
  type        = number
  description = "Grafana Cloud stack id (the N of the \"stacks-N\" namespace), shown on the stack's details page."
}

variable "grafana_public_url" {
  type        = string
  description = "Browser URL of the stack, e.g. https://example.grafana.net, used for the dashboard links in alert annotations."
}

variable "folder_uid" {
  type        = string
  description = "UID of the folder this module creates for GosSIP's alert rules and dashboard."
  default     = "gossip-alerts"
}

variable "folder_title" {
  type        = string
  description = "Title of that folder. The notification policy groups by grafana_folder, so it appears in notifications."
  default     = "GosSIP Alerts"
}

variable "gossip_service_name_regex" {
  type        = string
  description = "Regex (fully anchored) matching every GosSIP deployment's service_name (OTEL_SERVICE_NAME): gossip in production, gossip-Staging, gossip-Dedicated. The deployment label keys on the -Staging / -Dedicated suffix, so any other name it matches routes as production. The dashboard's service_name variable repeats this default; grafana_test.go keeps the two equal."
  default     = "gossip(-.+)?"
}

variable "prometheus_datasource_uid" {
  type        = string
  description = "UID (not name) of the Prometheus datasource holding GosSIP's OTLP metrics (Mimir)."
  default     = "grafanacloud-prom"
}

variable "loki_datasource_uid" {
  type        = string
  description = "UID of the Loki datasource holding GosSIP's OTLP logs; the dashboard's default for its loki variable."
  default     = "grafanacloud-logs"
}

variable "tempo_datasource_uid" {
  type        = string
  description = "UID of the Tempo datasource holding GosSIP's traces; the dashboard's default for its tempo variable."
  default     = "grafanacloud-traces"
}

variable "alert_eval_interval_seconds" {
  type        = number
  description = "How often every rule group is evaluated. GosSIP exports metrics every 60 s."
  default     = 60
}

variable "allow_ui_updates" {
  type        = bool
  description = "Allow saving the dashboard from the Grafana UI. UI edits are reverted by the next apply unless exported back into the JSON."
  default     = false
}

variable "docs_base_url" {
  type        = string
  description = "Prefix of the runbook links: each rule's runbook (a path in this repository, e.g. docs/operations.md#6-alerts) is appended to it."
  default     = "https://github.com/sapieonic/gossip/blob/main/"
}

variable "host_rules_enabled" {
  type        = bool
  description = "Create the host rules (UDP receive buffer errors, clock offset, spool disk). They read node_exporter series that a host agent (Grafana Alloy) must ship to the same stack, selected by node_selector."
  default     = false
}

variable "node_selector" {
  type        = string
  description = "Label matchers selecting the GosSIP hosts' node_exporter series, used by the host rules only."
  default     = "job=\"integrations/node_exporter\""
}

variable "manage_routing" {
  type        = bool
  description = "Create a Slack contact point and the stack's notification policy. The policy is a singleton for the whole stack: leave this false where another module (the consumer's) already owns routing, and route on service = gossip there (../README.md, \"Routing\")."
  default     = false
}

variable "contact_point_name" {
  type        = string
  description = "Name of the Slack contact point created with manage_routing."
  default     = "GosSIP Slack"
}

variable "slack_webhook_url" {
  type        = string
  sensitive   = true
  description = "Slack incoming-webhook URL every GosSIP alert posts to, used only with manage_routing. A secret: set TF_VAR_slack_webhook_url, never commit it."
  default     = ""

  validation {
    condition     = !var.manage_routing || startswith(var.slack_webhook_url, "https://hooks.slack.com/services/")
    error_message = "With manage_routing, slack_webhook_url must be a Slack incoming-webhook URL (https://hooks.slack.com/services/...)."
  }
}
