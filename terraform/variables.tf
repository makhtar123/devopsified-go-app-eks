variable "managed_node_group" {
  description = "Instance types and scaling settings for the EKS managed node group."

  type = object({
    instance_types = optional(list(string), ["t3.medium"])
    min_size       = optional(number, 3)
    max_size       = optional(number, 4)
    desired_size   = optional(number, 3)
  })

  default = {}
}

variable "route53_zone_name" {
  description = "Name of the public Route 53 hosted zone managed by ExternalDNS."
  type        = string
}
