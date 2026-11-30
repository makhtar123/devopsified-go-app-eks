terraform {
  backend "s3" {
    bucket       = "microservices-dev-s3"
    key          = "dev/eks/terraform.tfstate"
    region       = "us-east-2"
    encrypt      = true
    use_lockfile = true
  }
}