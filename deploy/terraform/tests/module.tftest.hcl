# terraform test: the module with a mocked AWS provider. No credentials, nothing is created.

mock_provider "aws" {
  mock_resource "aws_eip" {
    defaults = { public_ip = "13.200.10.20" }
  }
  mock_resource "aws_ecr_repository" {
    defaults = {
      arn            = "arn:aws:ecr:ap-south-1:111122223333:repository/gossip-test"
      repository_url = "111122223333.dkr.ecr.ap-south-1.amazonaws.com/gossip-test"
    }
  }
  mock_resource "aws_ssm_document" {
    defaults = { latest_version = "1" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::111122223333:role/gossip-test-edge" }
  }
  mock_resource "aws_sns_topic" {
    defaults = { arn = "arn:aws:sns:ap-south-1:111122223333:gossip-test-alarms" }
  }
  mock_resource "aws_secretsmanager_secret" {
    defaults = { arn = "arn:aws:secretsmanager:ap-south-1:111122223333:secret:gossip-test/x-AbCdEf" }
  }
}

mock_provider "random" {}

variables {
  aws_account_id = "111122223333"
  environment    = "test"
  image = {
    digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    version = "v2.0.0"
  }
  consumers = {
    agency = {
      callback_url         = "https://agency.example.com/api/v1/gossip/events"
      allowed_url_prefixes = ["https://agency.example.com/api/v1/", "wss://agency.example.com/api/v1/"]
      did_prefixes         = ["+9180471"]
      reserved_channels    = 60
      recording            = true
    }
    voice-core = {
      callback_url         = "https://voice.example.com:8443/hooks/gossip"
      inbound_offer_url    = "https://voice.example.com:8443/inbound/offer"
      allowed_url_prefixes = ["https://voice.example.com:8443/", "wss://voice.example.com:8443/media/"]
      did_prefixes         = ["+9180472"]
      reserved_channels    = 40
    }
  }
  trunks = {
    carrier-a = {
      signalling_cidrs = ["198.51.100.7/32"]
      signalling_port  = 5078
      media_cidrs      = ["198.51.100.0/27"]
      media_ports      = { from = 10200, to = 12200 }
    }
    carrier-b = {
      signalling_cidrs = ["198.51.100.7/32", "203.0.113.16/28"]
      tcp              = true
      media_cidrs      = ["198.51.100.0/27", "203.0.113.16/28"]
    }
  }
  control_client_cidrs = ["10.20.0.0/16"]
  ops_client_cidrs     = ["10.30.0.0/24"]
}

run "firewall" {
  command = apply

  assert {
    condition     = toset(keys(aws_vpc_security_group_ingress_rule.sip_udp)) == toset(["198.51.100.7/32", "203.0.113.16/28"])
    error_message = "SIP over UDP must be open to the signalling addresses only, once per address."
  }
  assert {
    condition     = aws_vpc_security_group_ingress_rule.sip_udp["198.51.100.7/32"].description == "SIP UDP from carrier-a, carrier-b"
    error_message = "An address shared by two trunks must be one rule naming both."
  }
  assert {
    condition     = alltrue([for r in aws_vpc_security_group_ingress_rule.sip_udp : r.from_port == 5060 && r.to_port == 5060 && r.ip_protocol == "udp"])
    error_message = "Inbound SIP is on our port 5060, whatever port the carrier uses."
  }
  assert {
    condition     = toset(keys(aws_vpc_security_group_ingress_rule.rtp)) == toset(["198.51.100.0/27", "203.0.113.16/28"]) && alltrue([for r in aws_vpc_security_group_ingress_rule.rtp : r.from_port == 10000 && r.to_port == 19999 && r.ip_protocol == "udp"])
    error_message = "RTP must be open to the media addresses only, on 10000-19999."
  }
  assert {
    condition = alltrue([
      for r in concat(
        values(aws_vpc_security_group_ingress_rule.sip_udp), values(aws_vpc_security_group_ingress_rule.sip_tcp),
        values(aws_vpc_security_group_ingress_rule.rtp), values(aws_vpc_security_group_ingress_rule.control_cidr),
        values(aws_vpc_security_group_ingress_rule.ops_cidr),
      ) : r.cidr_ipv4 != "0.0.0.0/0"
    ])
    error_message = "No port may be open to the internet."
  }
  assert {
    condition     = keys(aws_vpc_security_group_ingress_rule.control_cidr) == ["10.20.0.0/16"] && aws_vpc_security_group_ingress_rule.control_cidr["10.20.0.0/16"].from_port == 8080 && keys(aws_vpc_security_group_ingress_rule.ops_cidr) == ["10.30.0.0/24"] && aws_vpc_security_group_ingress_rule.ops_cidr["10.30.0.0/24"].from_port == 9090
    error_message = "The control API and ops must be open to their named private clients only."
  }
  assert {
    condition     = toset(keys(aws_vpc_security_group_egress_rule.sip)) == toset(["udp/5078/198.51.100.7/32", "udp/5060/198.51.100.7/32", "tcp/5060/198.51.100.7/32", "udp/5060/203.0.113.16/28", "tcp/5060/203.0.113.16/28"])
    error_message = "Outbound SIP must follow each trunk's own port and transport."
  }
  assert {
    condition     = toset(keys(aws_vpc_security_group_egress_rule.consumer_ports)) == toset(["8443"])
    error_message = "A consumer URL on another port needs its own outbound rule."
  }
}

run "edge_configuration" {
  command = apply

  assert {
    condition     = local.managed_env.GOSSIP_EXTERNAL_IP == "13.200.10.20" && local.managed_env.GOSSIP_BIND_IP == "10.60.0.10"
    error_message = "The edge must advertise the Elastic IP and bind the private address."
  }
  assert {
    condition     = local.managed_env.GOSSIP_CONSUMER_VOICE_CORE_INBOUND_OFFER_URL == "https://voice.example.com:8443/inbound/offer" && !contains(keys(local.managed_env), "GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL")
    error_message = "Optional consumer settings must be left out when unset."
  }
  assert {
    condition     = local.managed_env.GOSSIP_CONSUMER_AGENCY_RECORDING_PREFIX == "agency/" && !contains(keys(local.managed_env), "GOSSIP_CONSUMER_VOICE_CORE_RECORDING_BUCKET")
    error_message = "Only consumers with recording = true get the bucket."
  }
  assert {
    condition     = length(aws_ssm_document.deploy[0].content) < 60000 && !strcontains(aws_ssm_document.deploy[0].content, "{{")
    error_message = "The deploy document must fit SSM's 64 KB and hold no {{ }}, which SSM would interpret."
  }
  assert {
    condition     = aws_instance.edge.metadata_options[0].http_tokens == "required" && aws_ebs_volume.data.encrypted && aws_instance.edge.root_block_device[0].encrypted
    error_message = "IMDSv2 and encrypted disks are required."
  }
  assert {
    condition     = aws_instance.edge.instance_type == "t3.medium" && aws_instance.edge.credit_specification[0].cpu_credits == "unlimited"
    error_message = "A burstable instance must never be throttled during calls."
  }
}

run "first_apply_without_an_image" {
  command = plan

  variables {
    image = null
  }

  assert {
    condition     = length(aws_ssm_association.deploy) == 0 && length(aws_ssm_document.deploy) == 0
    error_message = "Without an image nothing may be deployed."
  }
}

run "peers_a_consumer_vpc" {
  command = plan

  variables {
    peer_vpcs = {
      agency = { vpc_id = "vpc-0123456789abcdef0", cidr = "172.31.0.0/16", route_table_ids = ["rtb-0123456789abcdef0"] }
    }
    control_client_security_group_ids = ["sg-0123456789abcdef0"]
  }

  assert {
    condition     = aws_route.to_consumer["agency"].destination_cidr_block == "172.31.0.0/16" && aws_route.from_consumer["agency/rtb-0123456789abcdef0"].destination_cidr_block == "10.60.0.0/28"
    error_message = "Both sides need a route, and the consumer's only to the edge's subnet."
  }
  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.control_group) == 1
    error_message = "The consumer's security group must reach the control API."
  }
}

run "refuses_overlapping_peer" {
  command = plan

  variables {
    peer_vpcs = { clash = { vpc_id = "vpc-0123456789abcdef0", cidr = "10.0.0.0/8" } }
  }

  expect_failures = [var.peer_vpcs]
}

run "larger_instance_has_no_credits" {
  command = plan

  variables {
    instance_type = "c7i.large"
  }

  assert {
    condition     = length(aws_instance.edge.credit_specification) == 0
    error_message = "Only burstable types take a credit specification."
  }
}

run "refuses_internet_wide_trunk" {
  command = plan

  variables {
    trunks = { any = { signalling_cidrs = ["0.0.0.0/0"], media_cidrs = ["0.0.0.0/0"] } }
  }

  expect_failures = [var.trunks]
}

run "refuses_public_control_client" {
  command = plan

  variables {
    control_client_cidrs = ["203.0.113.0/24"]
  }

  expect_failures = [var.control_client_cidrs]
}

run "refuses_secret_in_extra_env" {
  command = plan

  variables {
    extra_env = { GOSSIP_ADMIN_TOKEN = "not-here" }
  }

  expect_failures = [var.extra_env]
}

run "refuses_override_of_managed_setting" {
  command = plan

  variables {
    extra_env = { GOSSIP_BIND_IP = "0.0.0.0" }
  }

  expect_failures = [aws_ssm_document.deploy]
}
