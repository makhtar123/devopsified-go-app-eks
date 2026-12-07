# Operating Go Microservices on Amazon EKS

This DevOps portfolio project deploys and operates an existing Go order-fulfillment application on Amazon EKS. It focuses on provisioning the cluster, securing access, automating releases, and observing the application in operation.

## Tools and technologies

| Area | Tools and technologies | Role in this project |
| --- | --- | --- |
| GitOps | Argo CD, Helm | Package workloads and reconcile platform components and applications from Git. |
| Traffic and DNS | AWS Load Balancer Controller, ExternalDNS | Provision the ALB from Gateway API resources and publish DNS records. |
| Mesh and certificates | Istio ambient mode, cert-manager | Encrypt traffic between workloads with mTLS and manage Kubernetes certificates. |
| Access and secrets | Tailscale, EKS Pod Identity Agent, External Secrets Operator (ESO) | Connect operators to the private Kubernetes API, provide AWS credentials to workloads, and sync secrets from AWS. |
| Capacity and storage | Karpenter, Metrics Server, Amazon EBS CSI driver | Provision worker nodes, supply resource metrics for autoscaling, and provision persistent volumes. |
| Observability | Prometheus, Grafana, Kiali | Collect cluster metrics, visualize them in dashboards, and inspect service mesh traffic. |

## Cluster architecture

Terraform provisions the EKS cluster and its VPC. A managed Bottlerocket node group provides baseline capacity, and Karpenter adds nodes when workloads need more room. Helm packages the Go services, PostgreSQL, and Redis. PostgreSQL, Redis, and Prometheus use the persistent gp3 volumes through the Amazon EBS CSI driver. Application services publish order workflow events to Amazon SQS, where a worker consumes them. A dead-letter queue holds messages that exceed the configured receive limit. [Terraform configuration](terraform/) · [Helm charts](charts/)

![Cluster Architecture](images/Secure-GitOps-AWS-EKS-Architecture.png)

### Gateway API, HTTPS, and mesh mTLS

The platform uses Kubernetes Gateway API for application routing. `GatewayClass` selects the controller, `Gateway` declares listeners, and `HTTPRoute` maps paths to services. This lets the platform define entry points and routing rules separately. The AWS Load Balancer Controller provisions the public ALB, and ExternalDNS publishes the application hostname in Route 53. [Gateway manifests](k8s/networking/gateway-api.yaml) · [Gateway API documentation](https://gateway-api.sigs.k8s.io/docs/introduction/)

The ALB redirects HTTP to HTTPS and terminates public TLS using an AWS Certificate Manager certificate. It forwards HTTP inside the VPC to the Istio ingress gateway, which routes `/api` and `/auth` to the Go API gateway and the dashboard paths to the dashboard service. Istio ambient mode uses ztunnel for workload-to-workload mTLS, with a `STRICT` policy requiring mTLS for mesh-enrolled workloads. The Istio ingress gateway accepts HTTP from the ALB and uses Istio mTLS to reach the enrolled backends. [Mesh policy](k8s/networking/network-security.yaml) · [Istio ambient data plane](https://istio.io/latest/docs/ambient/architecture/data-plane/)

### Private cluster access through Tailscale

The EKS Kubernetes API has private endpoint access enabled and public access disabled. Terraform provisions a private EC2 instance with Tailscale installed, IP forwarding enabled, and AWS Systems Manager access for setup. The cluster security group permits HTTPS from the subnet router’s security group. To connect an operator workstation, enroll the router in the tailnet, advertise and approve the routes to the private endpoint, and allow access in the tailnet policy. IAM authentication and Kubernetes RBAC still control what operators can do through `kubectl`. [Tailscale Terraform](terraform/tailscale.tf) · [Tailscale subnet router setup](https://tailscale.com/docs/features/subnet-routers/how-to/setup)

### Workload identity and secrets

EKS Pod Identity maps Kubernetes service accounts to scoped IAM roles and supplies workloads with short-lived AWS credentials. SQS producers and the worker use separate roles so each receives only the permissions it needs. External Secrets Operator (ESO) uses its own role to read PostgreSQL credentials and the JWT signing secret from AWS Secrets Manager, and the SQS queue URL from Systems Manager Parameter Store. AWS holds the source values outside the cluster and Git. ESO syncs runtime copies into Kubernetes `Secret` objects for workloads to consume. [Pod Identity documentation](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-how-it-works.html) · [External Secrets manifests](k8s/platform/external-secrets/)

## GitOps and observability

Argo CD uses an **app-of-apps** pattern. The root `Application` reads the child applications from Git, and those children deploy the controllers, platform resources, data stores, workloads, and monitoring stack. Sync waves place CRDs and controllers ahead of their dependents. Automated sync keeps managed resources aligned with Git, with pruning and self-healing enabled where configured. [Root application](argocd/root-app.yaml) · [Child applications](argocd/applications/)

The `kube-prometheus-stack` chart installs Prometheus and Grafana. Prometheus scrapes cluster and workload metrics, with a `PodMonitor` for Istio’s ztunnel metrics. Grafana dashboards help investigate resource usage and workload health. Kiali uses Prometheus data to visualize traffic between mesh workloads. [Monitoring application](argocd/applications/monitoring-stack.yaml) · [ztunnel PodMonitor](k8s/networking/ztunnel-monitoring.yaml) · [Kiali application](argocd/applications/istio/kiali.yaml)

## Continuous integration

GitHub Actions runs the Go tests, scans container images with Trivy, and tests the full application stack in Docker Compose. Successful releases on `main` publish changed service images to GitHub Container Registry and update the corresponding Helm image tags. Separate workflows validate Kubernetes manifests, Helm charts, and Terraform configuration. [Go and image workflow](.github/workflows/app-ci.yaml) · [Kubernetes workflow](.github/workflows/k8s-ci.yaml) · [Terraform workflow](.github/workflows/terraform-ci.yaml)

## Proof of work

### Order fulfillment

![Order fulfillment dashboard showing application activity](images/order-platform.png)

### GitOps deployment

![Argo CD application dashboard showing sync and health status](images/argocd.png)

### Cluster monitoring

![Grafana dashboard showing cluster metrics](images/grafana-dashboard.png)

### Service mesh traffic

![Kiali traffic graph showing connections between Istio workloads](images/kiali-dashboard.png)
