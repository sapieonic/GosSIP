# terraform test: mocked AWS and Google providers. No credentials, nothing is created.

mock_provider "aws" {
  mock_resource "aws_vpn_connection" {
    defaults = {
      tunnel1_address            = "13.200.1.1"
      tunnel1_preshared_key      = "key-one"
      tunnel1_vgw_inside_address = "169.254.10.1"
      tunnel1_cgw_inside_address = "169.254.10.2"
      tunnel2_address            = "13.200.2.2"
      tunnel2_preshared_key      = "key-two"
      tunnel2_vgw_inside_address = "169.254.20.1"
      tunnel2_cgw_inside_address = "169.254.20.2"
    }
  }
}

# Mocks leave the gateway's vpn_interfaces empty (a computed block), so the address AWS gets from it
# (aws_customer_gateway.gcp) is not covered here.
mock_provider "google" {}

variables {
  aws_account_id   = "111122223333"
  environment      = "test"
  gcp_project      = "p"
  gcp_client_cidrs = ["10.160.0.2/32"]
}

run "both_tunnels_match" {
  command = apply

  assert {
    condition     = alltrue([for t in google_compute_vpn_tunnel.aws : t.vpn_gateway_interface == 0])
    error_message = "Both tunnels must end on interface 0, the address AWS is given."
  }
  assert {
    condition = (
      nonsensitive(google_compute_vpn_tunnel.aws["a"].shared_secret) == "key-one" && google_compute_router_peer.aws["a"].peer_ip_address == "169.254.10.1" && google_compute_router_interface.aws["a"].ip_range == "169.254.10.2/30" &&
      nonsensitive(google_compute_vpn_tunnel.aws["b"].shared_secret) == "key-two" && google_compute_router_peer.aws["b"].peer_ip_address == "169.254.20.1" && google_compute_router_interface.aws["b"].ip_range == "169.254.20.2/30"
    )
    error_message = "Each Google tunnel must use its AWS tunnel's key and inside addresses."
  }
  assert {
    condition     = { for i in google_compute_external_vpn_gateway.aws.interface : i.id => i.ip_address } == { 0 = "13.200.1.1", 1 = "13.200.2.2" }
    error_message = "The AWS endpoints must be in tunnel order."
  }
  assert {
    condition     = [for r in google_compute_router.gossip.bgp[0].advertised_ip_ranges : r.range] == ["10.160.0.2/32"] && google_compute_router.gossip.bgp[0].advertise_mode == "CUSTOM"
    error_message = "Only the consumers' addresses may be announced to AWS."
  }
}

run "refuses_public_client" {
  command = plan

  variables {
    gcp_client_cidrs = ["34.93.0.0/24"]
  }

  expect_failures = [var.gcp_client_cidrs]
}
