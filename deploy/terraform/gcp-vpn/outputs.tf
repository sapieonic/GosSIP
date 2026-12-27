output "tunnel_status_command" {
  description = "Shows whether both tunnels are up, seen from AWS."
  value       = "aws ec2 describe-vpn-connections --region ap-south-1 --vpn-connection-ids ${aws_vpn_connection.gcp.id} --query 'VpnConnections[0].VgwTelemetry[].[OutsideIpAddress,Status,StatusMessage]' --output table"
}
