# Private path from consumers in other VPCs of this account and region (for example Agency) to
# the control API. Callbacks and media go the other way over the consumers' public HTTPS, and need
# nothing here. Consumers in Google Cloud: gcp-vpn/.
#
# Peering only creates the path. Who may use it is control_client_* and ops_client_*.

resource "aws_vpc_peering_connection" "consumer" {
  for_each = var.peer_vpcs

  vpc_id      = aws_vpc.main.id
  peer_vpc_id = each.value.vpc_id
  auto_accept = true

  tags = { Name = "${local.name}-${each.key}" }
}

resource "aws_route" "to_consumer" {
  for_each = var.peer_vpcs

  route_table_id            = aws_route_table.public.id
  destination_cidr_block    = each.value.cidr
  vpc_peering_connection_id = aws_vpc_peering_connection.consumer[each.key].id
}

# In the consumer's own route tables: only the edge's subnet, nothing else of this VPC.
resource "aws_route" "from_consumer" {
  for_each = {
    for r in flatten([
      for name, p in var.peer_vpcs : [for rt in p.route_table_ids : { name = name, route_table_id = rt }]
    ]) : "${r.name}/${r.route_table_id}" => r
  }

  route_table_id            = each.value.route_table_id
  destination_cidr_block    = local.subnet_cidr
  vpc_peering_connection_id = aws_vpc_peering_connection.consumer[each.value.name].id
}
