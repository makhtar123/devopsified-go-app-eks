module "sqs" {
  source  = "terraform-aws-modules/sqs/aws"
  version = "5.2.2"
  name    = "${local.name}-microservices-events"

  visibility_timeout_seconds = 30
  receive_wait_time_seconds  = 20
  sqs_managed_sse_enabled    = true

  create_dlq = true
  dlq_name   = "microservices-dlq"

  dlq_message_retention_seconds = 1209600

  redrive_policy = {
    maxReceiveCount = 3
  }
  tags = local.tags
}
module "sqs_producer_pod_identity" {
  source  = "terraform-aws-modules/eks-pod-identity/aws"
  version = "2.11.0"

  name = "${local.name}-sqs-producer"

  attach_custom_policy = true

  policy_statements = [
    {
      sid       = "SQSProducer"
      effect    = "Allow"
      actions   = ["sqs:SendMessage"]
      resources = [module.sqs.queue_arn]
    }
  ]

  associations = {
    producer = {
      cluster_name    = module.eks.cluster_name
      namespace       = "default"
      service_account = "sqs-producer"
    }
  }
  tags = local.tags
}

module "sqs_consumer_pod_identity" {
  source  = "terraform-aws-modules/eks-pod-identity/aws"
  version = "2.11.0"

  name = "${local.name}-sqs-consumer"

  attach_custom_policy = true

  policy_statements = [
    {
      sid    = "SQSConsumer"
      effect = "Allow"

      actions = [
        "sqs:ReceiveMessage",
        "sqs:DeleteMessage",
        "sqs:ChangeMessageVisibility",
        "sqs:GetQueueAttributes"
      ]

      resources = [module.sqs.queue_arn]
    }
  ]

  associations = {
    consumer = {
      cluster_name    = module.eks.cluster_name
      namespace       = "default"
      service_account = "sqs-consumer"
    }
  }
  tags = local.tags
}

resource "aws_ssm_parameter" "sqs_queue_url" {
  name  = "/microservices/sqs/queue-url"
  type  = "String"
  value = module.sqs.queue_url
  tags  = local.tags
}
