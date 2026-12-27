# Site-to-site VPN between the GosSIP VPC and a Google Cloud network, so that consumers in Google
# Cloud reach the control API privately.
#
# One AWS VPN connection has two tunnels, on two AWS endpoints. Both end on one interface of the
# Google gateway. AWS maintenance takes down one tunnel at a time and BGP moves to the other.
# Google's 99.99 % SLA would need a second connection (four tunnels), at twice the price.

locals {
  name = "gossip-${var.environment}"

  tunnels = {
    a = {
      interface  = 0
      address    = aws_vpn_connection.gcp.tunnel1_address
      key        = aws_vpn_connection.gcp.tunnel1_preshared_key
      aws_inside = aws_vpn_connection.gcp.tunnel1_vgw_inside_address
      gcp_inside = aws_vpn_connection.gcp.tunnel1_cgw_inside_address
    }
    b = {
      interface  = 1
      address    = aws_vpn_connection.gcp.tunnel2_address
      key        = aws_vpn_connection.gcp.tunnel2_preshared_key
      aws_inside = aws_vpn_connection.gcp.tunnel2_vgw_inside_address
      gcp_inside = aws_vpn_connection.gcp.tunnel2_cgw_inside_address
    }
  }
}

# ---- AWS side -------------------------------------------------------------------

data "aws_vpc" "gossip" {
  tags = { Name = local.name }
}

data "aws_route_table" "gossip" {
  vpc_id = data.aws_vpc.gossip.id
  tags   = { Name = "${local.name}-public" }
}

resource "aws_vpn_gateway" "gossip" {
  vpc_id          = data.aws_vpc.gossip.id
  amazon_side_asn = var.aws_asn

  tags = { Name = local.name }
}

# Routes learned from Google (gcp_client_cidrs only) appear in the edge's route table.
resource "aws_vpn_gateway_route_propagation" "gossip" {
  vpn_gateway_id = aws_vpn_gateway.gossip.id
  route_table_id = data.aws_route_table.gossip.id
}

resource "aws_customer_gateway" "gcp" {
  type       = "ipsec.1"
  bgp_asn    = var.gcp_asn
  ip_address = one([for i in google_compute_ha_vpn_gateway.gossip.vpn_interfaces : i.ip_address if i.id == 0])

  tags = { Name = "${local.name}-gcp" }
}

# One strong algorithm per step, which both sides support. Offering every one AWS knows makes
# renegotiation with Google unreliable.
resource "aws_vpn_connection" "gcp" {
  type                = "ipsec.1"
  vpn_gateway_id      = aws_vpn_gateway.gossip.id
  customer_gateway_id = aws_customer_gateway.gcp.id

  tunnel1_ike_versions                 = ["ikev2"]
  tunnel1_phase1_encryption_algorithms = ["AES256"]
  tunnel1_phase1_integrity_algorithms  = ["SHA2-256"]
  tunnel1_phase1_dh_group_numbers      = [14]
  tunnel1_phase2_encryption_algorithms = ["AES256"]
  tunnel1_phase2_integrity_algorithms  = ["SHA2-256"]
  tunnel1_phase2_dh_group_numbers      = [14]

  tunnel2_ike_versions                 = ["ikev2"]
  tunnel2_phase1_encryption_algorithms = ["AES256"]
  tunnel2_phase1_integrity_algorithms  = ["SHA2-256"]
  tunnel2_phase1_dh_group_numbers      = [14]
  tunnel2_phase2_encryption_algorithms = ["AES256"]
  tunnel2_phase2_integrity_algorithms  = ["SHA2-256"]
  tunnel2_phase2_dh_group_numbers      = [14]

  tags = { Name = "${local.name}-gcp" }
}

# ---- Google Cloud side ------------------------------------------------------------

data "google_compute_network" "consumers" {
  name = var.gcp_network
}

resource "google_compute_ha_vpn_gateway" "gossip" {
  name    = local.name
  region  = var.gcp_region
  network = data.google_compute_network.consumers.id
}

resource "google_compute_external_vpn_gateway" "aws" {
  name            = "${local.name}-aws"
  redundancy_type = "TWO_IPS_REDUNDANCY"

  dynamic "interface" {
    for_each = local.tunnels
    content {
      id         = interface.value.interface
      ip_address = interface.value.address
    }
  }
}

# Announces the consumers' addresses only, not the whole network.
resource "google_compute_router" "gossip" {
  name    = local.name
  region  = var.gcp_region
  network = data.google_compute_network.consumers.id

  bgp {
    asn            = var.gcp_asn
    advertise_mode = "CUSTOM"

    dynamic "advertised_ip_ranges" {
      for_each = var.gcp_client_cidrs
      content {
        range = advertised_ip_ranges.value
      }
    }
  }
}

resource "google_compute_vpn_tunnel" "aws" {
  for_each = local.tunnels

  name                            = "${local.name}-aws-${each.key}"
  region                          = var.gcp_region
  vpn_gateway                     = google_compute_ha_vpn_gateway.gossip.id
  vpn_gateway_interface           = 0
  peer_external_gateway           = google_compute_external_vpn_gateway.aws.id
  peer_external_gateway_interface = each.value.interface
  router                          = google_compute_router.gossip.id
  ike_version                     = 2
  shared_secret                   = each.value.key
}

resource "google_compute_router_interface" "aws" {
  for_each = local.tunnels

  name       = "aws-${each.key}"
  region     = var.gcp_region
  router     = google_compute_router.gossip.name
  ip_range   = "${each.value.gcp_inside}/30"
  vpn_tunnel = google_compute_vpn_tunnel.aws[each.key].name
}

resource "google_compute_router_peer" "aws" {
  for_each = local.tunnels

  name            = "aws-${each.key}"
  region          = var.gcp_region
  router          = google_compute_router.gossip.name
  interface       = google_compute_router_interface.aws[each.key].name
  peer_asn        = var.aws_asn
  peer_ip_address = each.value.aws_inside
}
