locals {
  region = "ap-south-1" # Mumbai. Everything in this module is created here.
  name   = "gossip-${var.environment}"

  subnet_cidr = cidrsubnet(var.vpc_cidr, 28 - tonumber(split("/", var.vpc_cidr)[1]), 0)
  private_ip  = cidrhost(local.subnet_cidr, 10)

  sip_port     = 5060
  rtp_ports    = { from = 10000, to = 19999 }
  control_port = 8080
  ops_port     = 9090

  consumer_env_id = { for id in keys(var.consumers) : id => upper(replace(id, "-", "_")) }

  recording_consumers = toset([for id, c in var.consumers : id if c.recording])

  # Generated tokens and signing secrets, by the file name each has under /run/secrets.
  generated_secrets = merge(
    { admin_token = "admin-token" },
    { for id in keys(var.consumers) : "${id}_tokens" => "consumers/${id}/tokens" },
    { for id in keys(var.consumers) : "${id}_callback_secrets" => "consumers/${id}/callback-secrets" },
  )

  # deploy/gossip.env.example, filled in. No secrets: those are the *_FILE paths.
  managed_env = merge(
    {
      GOSSIP_EXTERNAL_IP                  = aws_eip.edge.public_ip
      GOSSIP_BIND_IP                      = local.private_ip
      GOSSIP_SIP_UDP_PORT                 = local.sip_port
      GOSSIP_SIP_TCP_PORT                 = local.sip_port
      GOSSIP_RTP_PORTS                    = "${local.rtp_ports.from}-${local.rtp_ports.to}"
      GOSSIP_CONTROL_ADDR                 = "${local.private_ip}:${local.control_port}"
      GOSSIP_OPS_ADDR                     = "${local.private_ip}:${local.ops_port}"
      GOSSIP_ADMIN_TOKEN_FILE             = "/run/secrets/admin_token"
      GOSSIP_LOG_LEVEL                    = var.log_level
      GOSSIP_GLOBAL_CHANNELS              = var.global_channels
      GOSSIP_DRAIN_DEADLINE               = "${var.drain_deadline_seconds}s"
      GOSSIP_SPOOL_DIR                    = "/var/spool/gossip"
      GOSSIP_ALLOWED_DESTINATION_PREFIXES = join(",", var.allowed_destination_prefixes)
      GOSSIP_CONSUMERS                    = join(",", keys(var.consumers))
    },
    var.otel == null ? {} : {
      OTEL_ENABLED                    = "true"
      OTEL_EXPORTER_OTLP_ENDPOINT     = var.otel.endpoint
      OTEL_SERVICE_NAME               = var.otel.service_name
      OTEL_EXPORTER_OTLP_HEADERS_FILE = "/run/secrets/otel_headers"
    },
    [
      for id, c in var.consumers : {
        for k, v in {
          TOKENS_FILE            = "/run/secrets/${id}_tokens"
          CALLBACK_SECRETS_FILE  = "/run/secrets/${id}_callback_secrets"
          CALLBACK_URL           = c.callback_url
          INBOUND_OFFER_URL      = c.inbound_offer_url
          ALLOWED_URL_PREFIXES   = join(",", c.allowed_url_prefixes)
          DID_PREFIXES           = length(c.did_prefixes) > 0 ? join(",", c.did_prefixes) : null
          RESERVED_CHANNELS      = c.reserved_channels
          MAX_CHANNELS           = c.max_channels
          CPS                    = c.cps
          RECORDING_BUCKET       = c.recording ? local.recordings_bucket : null
          RECORDING_PREFIX       = c.recording ? "${id}/" : null
          RECORDING_REGION       = c.recording ? local.region : null
          RECORDING_BUCKET_OWNER = c.recording ? var.aws_account_id : null
        } : "GOSSIP_CONSUMER_${local.consumer_env_id[id]}_${k}" => v if v != null
      }
    ]...
  )

  recordings_bucket = "${local.name}-recordings-${var.aws_account_id}"
}
