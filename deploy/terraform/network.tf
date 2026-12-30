resource "aws_vpc" "main" {
  cidr_block           = var.vpc_cidr
  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = { Name = local.name }
}

# The VPC's default group allows everything between its members. Emptied, so nothing can use it.
resource "aws_default_security_group" "main" {
  vpc_id = aws_vpc.main.id

  tags = { Name = "${local.name}-default-unused" }
}

resource "aws_internet_gateway" "main" {
  vpc_id = aws_vpc.main.id

  tags = { Name = local.name }
}

resource "aws_subnet" "public" {
  vpc_id                  = aws_vpc.main.id
  cidr_block              = local.subnet_cidr
  availability_zone       = var.availability_zone
  map_public_ip_on_launch = false

  tags = { Name = "${local.name}-public" }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.main.id

  tags = { Name = "${local.name}-public" }
}

# A separate resource, so routes for a VPC peering can be added without a conflict.
resource "aws_route" "internet" {
  route_table_id         = aws_route_table.public.id
  destination_cidr_block = "0.0.0.0/0"
  gateway_id             = aws_internet_gateway.main.id
}

resource "aws_route_table_association" "public" {
  subnet_id      = aws_subnet.public.id
  route_table_id = aws_route_table.public.id
}

# Recording uploads stay on the AWS network. A gateway endpoint has no charge.
resource "aws_vpc_endpoint" "s3" {
  vpc_id            = aws_vpc.main.id
  service_name      = "com.amazonaws.${local.region}.s3"
  vpc_endpoint_type = "Gateway"
  route_table_ids   = [aws_route_table.public.id]

  tags = { Name = "${local.name}-s3" }
}

# The address the carriers allowlist, written into SIP and SDP.
resource "aws_eip" "edge" {
  domain = "vpc"

  tags = { Name = local.name }

  lifecycle {
    # Losing it means every carrier has to change its allowlist.
    prevent_destroy = true
  }
}

# The network interface outlives the instance, so a rebuilt host keeps its private address,
# Elastic IP and firewall, and has internet access from its first second.
resource "aws_network_interface" "edge" {
  subnet_id       = aws_subnet.public.id
  private_ips     = [local.private_ip]
  security_groups = [aws_security_group.edge.id]
  description     = "GosSIP edge (${var.environment})"

  tags = { Name = local.name }
}

resource "aws_eip_association" "edge" {
  allocation_id        = aws_eip.edge.id
  network_interface_id = aws_network_interface.edge.id
}
