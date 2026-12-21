# Distributed LLM Inference

A self-hosted, OpenAI-compatible LLM endpoint running on a **hybrid Kubernetes cluster**. The control plane is a small, always-on **AWS EKS** cluster. The GPU is **rented by the hour** from a GPU cloud and joins that cluster over a private WireGuard network.

One GitHub Actions run brings up the whole stack: network, cluster, GPU node, platform and model. Another run tears it all down.

> **Status:** works end to end. vLLM serves **Qwen3.8-27B (FP8)** on an **RTX 6000 Ada (48 GB)** over HTTPS. Current work: observability dashboards, then load testing.

---

## Why

The GPU is the expensive part, so the design keeps two planes apart:

- **Control plane (AWS):** small and always on. It runs EKS, GitOps, secrets, certificates and monitoring on a single `t3.large`.
- **Compute plane (rented GPU):** runs only when needed. It's created and destroyed with the rest of the stack, yet once it joins it's managed like any other node, with the same `kubectl`, GitOps, secrets and metrics.

## What happens on deploy

1. **Infrastructure (Pulumi, Go):** creates the VPC, the EKS cluster, IAM, Cilium networking and a Tailscale router. Secrets are generated and stored in AWS SSM.
2. **GPU node (Go CLI):** rents the GPU, pins a kernel, installs a matching NVIDIA driver, and joins the machine to EKS as a hybrid node.
3. **Platform (Argo CD):** syncs everything else from this repo: secrets, certificates, GPU Operator, monitoring and the vLLM deployment.
4. **Public endpoint:** Pulumi points a Cloudflare DNS record at the GPU node, and cert-manager issues a Let's Encrypt certificate.

## Tech stack

| Area | Tools |
|---|---|
| Infrastructure as code | Pulumi (Go), plus a Go CLI for the GPU provider's API |
| Cloud | AWS (EKS, EC2, IAM, SSM), Massed Compute (GPU), Cloudflare (DNS) |
| Networking | Cilium (eBPF, kube-proxy replacement, Gateway API, Hubble), Tailscale |
| Platform | Argo CD, External Secrets Operator, cert-manager + Let's Encrypt, NVIDIA GPU Operator |
| Model serving | vLLM, Qwen3.8-27B-FP8 |
| Observability | Prometheus, Grafana, Alertmanager, NVIDIA DCGM exporter |
| CI/CD | GitHub Actions |

## Repository layout

```
.github/workflows/   One-click deploy / destroy, platform bootstrap
infra/               Pulumi programs (AWS, DNS), GPU node CLI, node bootstrap scripts
manifests/           Argo CD applications and the Kubernetes manifests they deploy
dashboards/          Grafana dashboards as code
docs/                Technical details
diagrams/            Original design sketch
```

## Roadmap

- [x] Hybrid EKS cluster with a rented GPU node, fully automated up/down
- [x] GitOps platform, secrets management, TLS, GPU Operator
- [x] vLLM serving Qwen over a public HTTPS endpoint
- [x] Metrics collection (vLLM, GPU, platform)
- [ ] Grafana dashboards and alerting *(in progress)*
- [ ] Load testing and cost analysis
- [ ] Chaos testing and service-mesh mTLS
- [ ] Multiple GPU nodes and prefill/decode disaggregation

---

For the full technical write-up (networking, GPU node pipeline, secrets, configuration and how to deploy it yourself), see **[docs/architecture.md](docs/architecture.md)**.
