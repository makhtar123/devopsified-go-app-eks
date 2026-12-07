data "aws_route53_zone" "main" {
  name         = var.route53_zone_name
  private_zone = false
}

module "external_dns_pod_identity" {
  source  = "terraform-aws-modules/eks-pod-identity/aws"
  version = "~> 2.0"
  name    = "${local.name}-external-dns"

  attach_external_dns_policy = true

  external_dns_hosted_zone_arns = [
    data.aws_route53_zone.main.arn
  ]

  associations = {
    this = {
      cluster_name    = module.eks.cluster_name
      namespace       = "external-dns"
      service_account = "external-dns"
    }
  }

  tags = local.tags
}
