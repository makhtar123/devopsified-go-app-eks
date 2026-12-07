output "sqs_queue_url" {
  description = "URL of the application events queue."
  value       = module.sqs.queue_url
}

output "vpc-id" {
  description = "ID of VPC"
  value       = module.vpc.vpc_id
}
