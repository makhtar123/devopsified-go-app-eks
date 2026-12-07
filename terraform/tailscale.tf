data "aws_ssm_parameter" "tailscale_ami" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
}

resource "aws_iam_role" "tailscale" {
  name = "${local.name}-tailscale"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = "sts:AssumeRole"
      Principal = {
        Service = "ec2.amazonaws.com"
      }
    }]
  })

  tags = local.tags
}

resource "aws_iam_role_policy_attachment" "tailscale_ssm" {
  role       = aws_iam_role.tailscale.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_instance_profile" "tailscale" {
  name = "${local.name}-tailscale"
  role = aws_iam_role.tailscale.name
}

resource "aws_security_group" "tailscale" {
  name        = "${local.name}-tailscale"
  description = "Tailscale subnet router"
  vpc_id      = module.vpc.vpc_id

  tags = local.tags
}

resource "aws_vpc_security_group_egress_rule" "tailscale_https" {
  security_group_id = aws_security_group.tailscale.id

  cidr_ipv4   = "0.0.0.0/0"
  ip_protocol = "tcp"
  from_port   = 443
  to_port     = 443
}

resource "aws_vpc_security_group_egress_rule" "tailscale_stun" {
  security_group_id = aws_security_group.tailscale.id

  cidr_ipv4   = "0.0.0.0/0"
  ip_protocol = "udp"
  from_port   = 3478
  to_port     = 3478

  description = "Allow Tailscale STUN"
}

resource "aws_vpc_security_group_egress_rule" "tailscale_wireguard" {
  security_group_id = aws_security_group.tailscale.id

  cidr_ipv4   = "0.0.0.0/0"
  ip_protocol = "udp"
  from_port   = 41641
  to_port     = 41641

  description = "Allow default Tailscale WireGuard destination port"
}


resource "aws_instance" "tailscale" {
  ami           = data.aws_ssm_parameter.tailscale_ami.value
  instance_type = "t4g.micro"

  subnet_id                   = module.vpc.private_subnets[0]
  associate_public_ip_address = false

  vpc_security_group_ids = [
    aws_security_group.tailscale.id
  ]

  iam_instance_profile = aws_iam_instance_profile.tailscale.name

  source_dest_check = false

  metadata_options {
    http_endpoint = "enabled"
    http_tokens   = "required"
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 8
    encrypted   = true
  }

  user_data = <<-EOF
    #!/bin/bash
    set -e

    curl -fsSL https://tailscale.com/install.sh | sh

    systemctl enable --now tailscaled

    cat > /etc/sysctl.d/99-tailscale.conf <<'SYSCTL'
    net.ipv4.ip_forward = 1
    net.ipv6.conf.all.forwarding = 1
    SYSCTL

    sysctl --system
  EOF

  tags = merge(local.tags, {
    Name = "${local.name}-tailscale"
  })
}

output "tailscale_instance_id" {
  description = "EC2 instance ID of the Tailscale subnet router"
  value       = aws_instance.tailscale.id
}

output "tailscale_private_ip" {
  description = "Private IP of the Tailscale subnet router"
  value       = aws_instance.tailscale.private_ip
}

