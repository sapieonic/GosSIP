# ---- Account and naming ------------------------------------------------------

variable "aws_account_id" {
  type        = string
  description = "The 12-digit AWS account to deploy into. Credentials of another account are refused. Also the expected owner of the recordings bucket."

  validation {
    condition     = can(regex("^[0-9]{12}$", var.aws_account_id))
    error_message = "aws_account_id must be 12 digits."
  }
}

variable "environment" {
  type        = string
  description = "Environment name. Every resource is named gossip-<environment>. Use one state key per environment."
  default     = "production"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,19}$", var.environment))
    error_message = "environment must be 2-20 lower-case letters, digits or '-', starting with a letter."
  }
}

# ---- Release -----------------------------------------------------------------

variable "image" {
  type = object({
    digest  = string # sha256:... of the image in this module's ECR repository
    version = string # what that image reports (make -s print-version), checked after the deploy
  })
  description = "The GosSIP image to run. Null creates everything except the running service: use it for the first apply, before an image has been pushed. Changing it deploys on apply (drain, then restart)."
  default     = null

  validation {
    condition     = var.image == null || can(regex("^sha256:[0-9a-f]{64}$", var.image.digest))
    error_message = "image.digest must be sha256:<64 hex digits>. Tags are not accepted."
  }
  validation {
    condition     = var.image == null || can(regex("^[A-Za-z0-9._+-]+$", var.image.version))
    error_message = "image.version must be the version the image reports, for example v2.0.0."
  }
}

# ---- Network -----------------------------------------------------------------

variable "vpc_cidr" {
  type        = string
  description = "Private IPv4 range of the VPC (/16 to /24). Must not overlap a VPC you will peer with."
  default     = "10.60.0.0/16"

  validation {
    condition     = can(cidrhost(var.vpc_cidr, 0)) && try(tonumber(split("/", var.vpc_cidr)[1]) >= 16 && tonumber(split("/", var.vpc_cidr)[1]) <= 24, false)
    error_message = "vpc_cidr must be an IPv4 CIDR between /16 and /24."
  }
}

variable "availability_zone" {
  type        = string
  description = "Mumbai availability zone of the host and its data volume. Changing it later replaces both."
  default     = "ap-south-1a"

  validation {
    condition     = can(regex("^ap-south-1[a-c]$", var.availability_zone))
    error_message = "availability_zone must be ap-south-1a, ap-south-1b or ap-south-1c."
  }
}

# ---- Firewall ----------------------------------------------------------------

variable "trunks" {
  type = map(object({
    signalling_cidrs = list(string)
    signalling_port  = optional(number, 5060) # the carrier's SIP port
    tcp              = optional(bool, false)  # also open SIP over TCP
    media_cidrs      = list(string)
    media_ports      = optional(object({ from = number, to = number }), { from = 1024, to = 65535 }) # the carrier's RTP ports
  }))
  description = "The carriers allowed to exchange SIP and RTP with the host. Only these addresses reach the public ports. This opens the firewall only: the trunk itself is still pushed to the edge by a consumer."
  default     = {}

  validation {
    condition = alltrue(flatten([
      for t in var.trunks : [
        for c in concat(t.signalling_cidrs, t.media_cidrs) : try(cidrsubnet(c, 0, 0) == c && !strcontains(c, ":"), false)
      ]
    ]))
    error_message = "Every trunk CIDR must be an IPv4 network address such as 203.0.113.7/32 or 203.0.113.0/27 (no host bits set)."
  }
  validation {
    condition = alltrue(flatten([
      for t in var.trunks : [
        for c in concat(t.signalling_cidrs, t.media_cidrs) : try(tonumber(split("/", c)[1]) >= 16, false)
      ]
    ]))
    error_message = "Trunk CIDRs wider than /16 are refused: 5060 and the RTP range must not be open to the internet (docs/operations.md section 2)."
  }
  validation {
    condition     = alltrue([for name, t in var.trunks : can(regex("^[A-Za-z0-9_.-]{1,64}$", name)) && length(t.signalling_cidrs) > 0 && length(t.media_cidrs) > 0])
    error_message = "Each trunk needs a name of letters, digits, '_', '.' or '-', and at least one signalling and one media CIDR."
  }
}

variable "peer_vpcs" {
  type = map(object({
    vpc_id          = string
    cidr            = string                     # that VPC's IPv4 range
    route_table_ids = optional(list(string), []) # its route tables that need the way back to the edge
  }))
  description = "VPCs of consumers in this account and region, to connect privately. This creates the path only: also name their security group in control_client_security_group_ids."
  default     = {}

  validation {
    condition     = alltrue([for name, p in var.peer_vpcs : can(regex("^[a-z0-9-]{1,30}$", name)) && startswith(p.vpc_id, "vpc-") && try(cidrsubnet(p.cidr, 0, 0) == p.cidr, false)])
    error_message = "Each peer needs a lower-case name, a vpc-... id and that VPC's IPv4 range."
  }
  validation {
    # Two ranges overlap when they are equal once cut to the shorter prefix.
    condition = alltrue([
      for p in var.peer_vpcs : try(
        cidrsubnet("${split("/", p.cidr)[0]}/${min(split("/", p.cidr)[1], split("/", var.vpc_cidr)[1])}", 0, 0) !=
        cidrsubnet("${split("/", var.vpc_cidr)[0]}/${min(split("/", p.cidr)[1], split("/", var.vpc_cidr)[1])}", 0, 0),
        false
      )
    ])
    error_message = "A peer VPC's range overlaps vpc_cidr. AWS cannot peer them: choose another vpc_cidr."
  }
}

variable "control_client_cidrs" {
  type        = list(string)
  description = "Private CIDRs of the consumers' services allowed to call the control API (TCP 8080), for example a peered VPC."
  default     = []

  validation {
    condition     = alltrue([for c in var.control_client_cidrs : can(regex("^(10\\.|192\\.168\\.|172\\.(1[6-9]|2[0-9]|3[01])\\.)", c)) && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "control_client_cidrs must be private (RFC 1918) IPv4 network addresses: the control API is never public."
  }
}

variable "control_client_security_group_ids" {
  type        = list(string)
  description = "Security groups, in this VPC or a peered one, allowed to call the control API."
  default     = []
}

variable "ops_client_cidrs" {
  type        = list(string)
  description = "Private CIDRs allowed to read metrics and health (TCP 9090), for example Prometheus."
  default     = []

  validation {
    condition     = alltrue([for c in var.ops_client_cidrs : can(regex("^(10\\.|192\\.168\\.|172\\.(1[6-9]|2[0-9]|3[01])\\.)", c)) && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "ops_client_cidrs must be private (RFC 1918) IPv4 network addresses: the ops listener is never public."
  }
}

variable "ops_client_security_group_ids" {
  type        = list(string)
  description = "Security groups, in this VPC or a peered one, allowed to read metrics and health."
  default     = []
}

# ---- Host --------------------------------------------------------------------

variable "instance_type" {
  type        = string
  description = "x86_64 Nitro instance type. t3.medium suits up to about 80 simultaneous calls; use c7i.large for more (README.md, \"Instance size\")."
  default     = "t3.medium"

  validation {
    condition     = can(regex("^(c|m|r)[5-9](i|a|n|in|id|ad|i-flex|)\\.[a-z0-9]+$", var.instance_type)) || can(regex("^t3a?\\.[a-z0-9]+$", var.instance_type))
    error_message = "instance_type must be an x86_64 Nitro type (t3, or c/m/r generation 5 and later). Graviton is not supported: the image is built for amd64."
  }
}

variable "container_memory_mib" {
  type        = number
  description = "Memory limit of the GosSIP container. Go's soft limit is set to 90 % of it. Leave about 1 GiB of the instance for the OS."
  default     = 3072

  validation {
    condition     = var.container_memory_mib >= 512
    error_message = "container_memory_mib must be at least 512."
  }
}

variable "data_volume_gib" {
  type        = number
  description = "Encrypted volume for recordings that wait for upload and the crash-recovery journal. About 0.96 MB per recorded minute."
  default     = 50

  validation {
    condition     = var.data_volume_gib >= 10
    error_message = "data_volume_gib must be at least 10."
  }
}

variable "termination_protection" {
  type        = bool
  description = "Refuse to terminate the instance, also from Terraform. Set false and apply before a deliberate rebuild."
  default     = true
}

# ---- Edge configuration --------------------------------------------------------

variable "consumers" {
  type = map(object({
    callback_url         = string
    allowed_url_prefixes = list(string)
    inbound_offer_url    = optional(string)
    did_prefixes         = optional(list(string), [])
    reserved_channels    = optional(number, 0)
    max_channels         = optional(number)
    cps                  = optional(number, 5)
    recording            = optional(bool, false) # upload to this module's bucket under <consumer id>/
  }))
  description = "The services that use the edge, by consumer id. Each gets its own control token and callback signing secret in Secrets Manager."

  validation {
    condition     = length(var.consumers) > 0 && alltrue([for id, c in var.consumers : can(regex("^[a-z][a-z0-9-]{1,31}$", id))])
    error_message = "At least one consumer is needed, and ids must match ^[a-z][a-z0-9-]{1,31}$."
  }
  validation {
    condition     = alltrue([for c in var.consumers : startswith(c.callback_url, "https://") && (c.inbound_offer_url == null || startswith(coalesce(c.inbound_offer_url, "-"), "https://"))])
    error_message = "callback_url and inbound_offer_url must be https:// URLs."
  }
  validation {
    condition     = alltrue([for c in var.consumers : length(c.allowed_url_prefixes) > 0 && alltrue([for p in c.allowed_url_prefixes : can(regex("^(https|wss)://[^,\\s]+$", p))])])
    error_message = "allowed_url_prefixes needs at least one https:// or wss:// prefix per consumer, without commas or spaces."
  }
  validation {
    condition     = sum([for c in var.consumers : c.reserved_channels]) <= var.global_channels
    error_message = "The consumers' reserved_channels add up to more than global_channels."
  }
  validation {
    condition     = !contains(keys(var.consumers), "testportal")
    error_message = "The test portal is not deployed by this module and must not run beside production traffic (docs/test-portal.md)."
  }
}

variable "global_channels" {
  type        = number
  description = "Most simultaneous calls on the edge. Fit it to instance_type: above about 80, a t3.medium runs on paid CPU credits (README.md, \"Instance size\"). The RTP range holds 5000."
  default     = 100

  validation {
    condition     = var.global_channels >= 1 && var.global_channels <= 5000
    error_message = "global_channels must be between 1 and 5000."
  }
}

variable "allowed_destination_prefixes" {
  type        = list(string)
  description = "E.164 prefixes that may be dialled, edge-wide (toll-fraud guard)."
  default     = ["+91"]

  validation {
    condition     = length(var.allowed_destination_prefixes) > 0 && alltrue([for p in var.allowed_destination_prefixes : can(regex("^\\+[0-9]{1,15}$", p))])
    error_message = "allowed_destination_prefixes needs at least one E.164 prefix such as +91."
  }
}

variable "drain_deadline_seconds" {
  type        = number
  description = "How long live calls may finish when the service stops. No new calls are accepted meanwhile. The stop timeouts on the host are sized for at most 600."
  default     = 600

  validation {
    condition     = var.drain_deadline_seconds >= 10 && var.drain_deadline_seconds <= 600
    error_message = "drain_deadline_seconds must be between 10 and 600."
  }
}

variable "log_level" {
  type        = string
  description = "debug, info, warn or error."
  default     = "info"

  validation {
    condition     = contains(["debug", "info", "warn", "error"], var.log_level)
    error_message = "log_level must be debug, info, warn or error."
  }
}

variable "otel" {
  type = object({
    endpoint     = string # https://otlp-gateway-prod-ap-south-1.grafana.net/otlp
    service_name = string # gossip, gossip-Staging or gossip-Dedicated
  })
  description = "OpenTelemetry export to Grafana Cloud; null turns it off. Creates an empty secret for the Authorization header, which must be filled in before the next deploy (README)."
  default     = null

  validation {
    condition     = var.otel == null || (can(regex("^https://[^\\s]+$", var.otel.endpoint)) && can(regex("^[A-Za-z0-9._-]+$", var.otel.service_name)))
    error_message = "otel needs an https:// endpoint and a service_name."
  }
}

variable "extra_env" {
  type        = map(string)
  description = "Other edge settings from the README configuration table, for example GOSSIP_SESSION_EXPIRES. Not for secrets."
  default     = {}

  validation {
    condition     = alltrue([for k, v in var.extra_env : can(regex("^(GOSSIP|OTEL)_[A-Z0-9_]+$", k)) && !can(regex("[\\r\\n]", v))])
    error_message = "extra_env keys must be GOSSIP_* or OTEL_* variables, and values must be a single line."
  }
  validation {
    condition     = alltrue([for k in keys(var.extra_env) : !can(regex("(TOKENS?|SECRETS?|PASSWORD|HEADERS)(_FILE)?$", k))])
    error_message = "extra_env must not carry secrets: it is stored in Terraform state and in an SSM document. Use Secrets Manager."
  }
  validation {
    condition     = alltrue([for k in keys(var.extra_env) : !startswith(k, "GOSSIP_ALLOW_")])
    error_message = "The GOSSIP_ALLOW_* development switches are not allowed on this deployment."
  }
}

# ---- Recordings and alerts -----------------------------------------------------

variable "recording_retention_days" {
  type        = number
  description = "Delete recordings from S3 after this many days. Null keeps them until someone deletes them."
  default     = null

  validation {
    condition     = var.recording_retention_days == null || try(var.recording_retention_days >= 1, false)
    error_message = "recording_retention_days must be null or at least 1."
  }
}

variable "alarm_email" {
  type        = string
  description = "Address that gets the host alarms. AWS sends it a confirmation link first. Null creates the alarms and topic without a subscriber."
  default     = null
}
