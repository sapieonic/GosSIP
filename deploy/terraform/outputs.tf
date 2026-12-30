output "public_ip" {
  description = "The Elastic IP. Give it to every carrier for its signalling and media allowlist."
  value       = aws_eip.edge.public_ip
}

output "private_ip" {
  description = "The host's private address: control API on 8080, metrics and health on 9090."
  value       = local.private_ip
}

output "instance_id" {
  value = aws_instance.edge.id
}

output "ecr_repository_url" {
  description = "Push the image here, then set var.image to its digest."
  value       = aws_ecr_repository.gossip.repository_url
}

output "secret_names" {
  description = "Secrets Manager names (not values) of the generated tokens and signing secrets."
  value       = { for k, s in aws_secretsmanager_secret.generated : k => s.name }
}

output "recordings_bucket" {
  value = one(aws_s3_bucket.recordings[*].id)
}

output "vpc_id" {
  description = "For peering with the consumers' VPC."
  value       = aws_vpc.main.id
}

output "route_table_id" {
  description = "Add the route to a peered VPC here."
  value       = aws_route_table.public.id
}

output "security_group_id" {
  value = aws_security_group.edge.id
}

output "shell_command" {
  description = "Opens a shell on the host. There is no SSH."
  value       = "aws ssm start-session --region ${local.region} --target ${aws_instance.edge.id}"
}

output "control_api_tunnel_command" {
  description = "Makes the control API available on http://127.0.0.1:8080 of your machine."
  value       = "aws ssm start-session --region ${local.region} --target ${aws_instance.edge.id} --document-name AWS-StartPortForwardingSessionToRemoteHost --parameters host=${local.private_ip},portNumber=${local.control_port},localPortNumber=8080"
}

output "redeploy_command" {
  description = "Runs the deploy again, for example after a secret was changed. Does nothing when nothing changed."
  value       = var.image == null ? null : "aws ssm start-associations-once --region ${local.region} --association-ids ${aws_ssm_association.deploy[0].association_id}"
}
