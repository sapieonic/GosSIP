# The host's firewall (docs/operations.md sections 1 and 2). Anything not listed is dropped.
# Public: SIP and RTP, from the carriers in var.trunks only. Private: the control API and ops,
# from the clients named in the variables. No SSH: shell access is SSM Session Manager.
#
# Not listed because security groups do not filter them: the VPC's DNS resolver, Amazon Time
# Sync and the instance metadata service.

locals {
  # Two carriers may share an address, and AWS refuses duplicate rules, so rules are keyed by
  # what they open and the description names every trunk that needs them.
  sip_udp_sources = distinct(flatten([for t in var.trunks : t.signalling_cidrs]))
  sip_tcp_sources = distinct(flatten([for t in var.trunks : t.signalling_cidrs if t.tcp]))
  rtp_sources     = distinct(flatten([for t in var.trunks : t.media_cidrs]))

  sip_trunk_names = { for c in local.sip_udp_sources : c => join(", ", [for n, t in var.trunks : n if contains(t.signalling_cidrs, c)]) }
  rtp_trunk_names = { for c in local.rtp_sources : c => join(", ", [for n, t in var.trunks : n if contains(t.media_cidrs, c)]) }

  sip_destinations = {
    for d in distinct(flatten([
      for t in var.trunks : [
        for c in t.signalling_cidrs : [
          for proto in(t.tcp ? ["udp", "tcp"] : ["udp"]) : { proto = proto, cidr = c, port = t.signalling_port }
        ]
      ]
    ])) : "${d.proto}/${d.port}/${d.cidr}" => d
  }
  rtp_destinations = {
    for d in distinct(flatten([
      for t in var.trunks : [
        for c in t.media_cidrs : { cidr = c, from = t.media_ports.from, to = t.media_ports.to }
      ]
    ])) : "${d.from}-${d.to}/${d.cidr}" => d
  }

  # Ports other than 443 that the consumers' own URLs name.
  consumer_ports = toset(compact(flatten([
    for c in var.consumers : [
      for u in concat([c.callback_url], c.inbound_offer_url == null ? [] : [c.inbound_offer_url], c.allowed_url_prefixes) :
      try(regex("^[a-z]+://[^/:]+:([0-9]+)", u)[0], "") if !can(regex("^[a-z]+://[^/:]+:443(/|$)", u))
    ]
  ])))
}

resource "aws_security_group" "edge" {
  name        = "${local.name}-edge"
  description = "GosSIP edge: SIP and RTP from carriers, control API and ops from private clients"
  vpc_id      = aws_vpc.main.id

  tags = { Name = "${local.name}-edge" }
}

# ---- Inbound, public ------------------------------------------------------------

resource "aws_vpc_security_group_ingress_rule" "sip_udp" {
  for_each = toset(local.sip_udp_sources)

  security_group_id = aws_security_group.edge.id
  description       = substr("SIP UDP from ${local.sip_trunk_names[each.key]}", 0, 255)
  ip_protocol       = "udp"
  from_port         = local.sip_port
  to_port           = local.sip_port
  cidr_ipv4         = each.key
}

resource "aws_vpc_security_group_ingress_rule" "sip_tcp" {
  for_each = toset(local.sip_tcp_sources)

  security_group_id = aws_security_group.edge.id
  description       = substr("SIP TCP from ${local.sip_trunk_names[each.key]}", 0, 255)
  ip_protocol       = "tcp"
  from_port         = local.sip_port
  to_port           = local.sip_port
  cidr_ipv4         = each.key
}

resource "aws_vpc_security_group_ingress_rule" "rtp" {
  for_each = toset(local.rtp_sources)

  security_group_id = aws_security_group.edge.id
  description       = substr("RTP and RTCP from ${local.rtp_trunk_names[each.key]}", 0, 255)
  ip_protocol       = "udp"
  from_port         = local.rtp_ports.from
  to_port           = local.rtp_ports.to
  cidr_ipv4         = each.key
}

# Routers on the way say "packet too big" with this. It opens no port.
resource "aws_vpc_security_group_ingress_rule" "path_mtu" {
  security_group_id = aws_security_group.edge.id
  description       = "ICMP fragmentation needed (path MTU discovery)"
  ip_protocol       = "icmp"
  from_port         = 3
  to_port           = 4
  cidr_ipv4         = "0.0.0.0/0"
}

# ---- Inbound, private -----------------------------------------------------------

resource "aws_vpc_security_group_ingress_rule" "control_cidr" {
  for_each = toset(var.control_client_cidrs)

  security_group_id = aws_security_group.edge.id
  description       = "Control API from a consumer network"
  ip_protocol       = "tcp"
  from_port         = local.control_port
  to_port           = local.control_port
  cidr_ipv4         = each.key
}

resource "aws_vpc_security_group_ingress_rule" "control_group" {
  for_each = toset(var.control_client_security_group_ids)

  security_group_id            = aws_security_group.edge.id
  description                  = "Control API from a consumer security group"
  ip_protocol                  = "tcp"
  from_port                    = local.control_port
  to_port                      = local.control_port
  referenced_security_group_id = each.key

  # A group in another VPC can be named only once the VPCs are peered.
  depends_on = [aws_vpc_peering_connection.consumer]
}

resource "aws_vpc_security_group_ingress_rule" "ops_cidr" {
  for_each = toset(var.ops_client_cidrs)

  security_group_id = aws_security_group.edge.id
  description       = "Metrics and health from a monitoring network"
  ip_protocol       = "tcp"
  from_port         = local.ops_port
  to_port           = local.ops_port
  cidr_ipv4         = each.key
}

resource "aws_vpc_security_group_ingress_rule" "ops_group" {
  for_each = toset(var.ops_client_security_group_ids)

  security_group_id            = aws_security_group.edge.id
  description                  = "Metrics and health from a monitoring security group"
  ip_protocol                  = "tcp"
  from_port                    = local.ops_port
  to_port                      = local.ops_port
  referenced_security_group_id = each.key

  # A group in another VPC can be named only once the VPCs are peered.
  depends_on = [aws_vpc_peering_connection.consumer]
}

# ---- Outbound -------------------------------------------------------------------

resource "aws_vpc_security_group_egress_rule" "sip" {
  for_each = local.sip_destinations

  security_group_id = aws_security_group.edge.id
  description       = "SIP to a carrier"
  ip_protocol       = each.value.proto
  from_port         = each.value.port
  to_port           = each.value.port
  cidr_ipv4         = each.value.cidr
}

resource "aws_vpc_security_group_egress_rule" "rtp" {
  for_each = local.rtp_destinations

  security_group_id = aws_security_group.edge.id
  description       = "RTP and RTCP to a carrier"
  ip_protocol       = "udp"
  from_port         = each.value.from
  to_port           = each.value.to
  cidr_ipv4         = each.value.cidr
}

# Consumers' callbacks and media WebSockets, AWS APIs, S3, OTLP and OS packages. Their
# addresses change, so this is by port only.
resource "aws_vpc_security_group_egress_rule" "https" {
  security_group_id = aws_security_group.edge.id
  description       = "HTTPS and WSS to consumers and AWS APIs"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = "0.0.0.0/0"
}

resource "aws_vpc_security_group_egress_rule" "consumer_ports" {
  for_each = local.consumer_ports

  security_group_id = aws_security_group.edge.id
  description       = "HTTPS and WSS to a consumer on another port"
  ip_protocol       = "tcp"
  from_port         = tonumber(each.key)
  to_port           = tonumber(each.key)
  cidr_ipv4         = "0.0.0.0/0"
}
