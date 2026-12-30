variable "aws_account_id" {
  type        = string
  description = "The AWS account of the GosSIP host, as in the main module."

  validation {
    condition     = can(regex("^[0-9]{12}$", var.aws_account_id))
    error_message = "aws_account_id must be 12 digits."
  }
}

variable "environment" {
  type        = string
  description = "The main module's environment. Its VPC and route table are found by name."
  default     = "production"
}

variable "gcp_project" {
  type        = string
  description = "Google Cloud project of the consumers' VPC network."
}

variable "gcp_region" {
  type        = string
  description = "Region of the consumers' VMs."
  default     = "asia-south1"
}

variable "gcp_network" {
  type        = string
  description = "Name of the consumers' VPC network."
  default     = "default"
}

variable "gcp_client_cidrs" {
  type        = list(string)
  description = "Private addresses of the consumers, announced to AWS: a VM as x.x.x.x/32, or its subnet. Put the same list in the main module's control_client_cidrs."

  validation {
    condition     = length(var.gcp_client_cidrs) > 0 && alltrue([for c in var.gcp_client_cidrs : can(regex("^(10\\.|192\\.168\\.|172\\.(1[6-9]|2[0-9]|3[01])\\.)", c)) && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "gcp_client_cidrs needs at least one private (RFC 1918) IPv4 network address."
  }
}

variable "aws_asn" {
  type        = number
  description = "Private BGP AS number of the AWS side."
  default     = 64512
}

variable "gcp_asn" {
  type        = number
  description = "Private BGP AS number of the new Cloud Router. Must differ from aws_asn."
  default     = 65010

  validation {
    condition     = var.gcp_asn != var.aws_asn && var.gcp_asn >= 64512 && var.gcp_asn <= 65534
    error_message = "gcp_asn must be a private AS number (64512-65534) other than aws_asn."
  }
}
