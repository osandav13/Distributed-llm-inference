#!/bin/bash
set -euo pipefail
exec > >(tee -a /var/log/hybrid-gpu-node-bootstrap.log) 2>&1

TAILSCALE_AUTH_KEY="__TAILSCALE_AUTH_KEY__"
NODE_HOSTNAME="__NODE_HOSTNAME__"
NODE_IP="__NODE_IP__"
NODE_CIDR="__NODE_CIDR__"
CLUSTER_NAME="__CLUSTER_NAME__"
AWS_REGION="__AWS_REGION__"
K8S_VERSION="__K8S_VERSION__"
SSM_ACTIVATION_ID="__SSM_ACTIVATION_ID__"
SSM_ACTIVATION_CODE="__SSM_ACTIVATION_CODE__"

MAX_INSTALL_ATTEMPTS=5

retry() {
  local attempt=1 backoff=5
  until "$@"; do
    if [ "${attempt}" -ge "${MAX_INSTALL_ATTEMPTS}" ]; then
      echo "'$*' failed after ${attempt} attempts, giving up" >&2
      return 1
    fi
    echo "'$*' attempt ${attempt}/${MAX_INSTALL_ATTEMPTS} failed, retrying in ${backoff}s" >&2
    sleep "${backoff}"
    attempt=$((attempt + 1))
    backoff=$((backoff * 2))
  done
}

# the node ip lives on a dummy interface so it stays inside remoteNodeNetworkCidr
# regardless of the provider's public/private addressing.
ip link show hybrid0 >/dev/null 2>&1 || ip link add hybrid0 type dummy
ip addr show dev hybrid0 | grep -q "${NODE_IP}/32" || ip addr add "${NODE_IP}/32" dev hybrid0
ip link set hybrid0 up

echo 'net.ipv4.ip_forward = 1' > /etc/sysctl.d/99-tailscale.conf
echo 'net.ipv6.conf.all.forwarding = 1' >> /etc/sysctl.d/99-tailscale.conf
sysctl -p /etc/sysctl.d/99-tailscale.conf

# install tailscale and join the tailnet, advertising the node ip so the
# aws side tailscale router can reach kubelet
retry sh -c 'curl -fsSL https://tailscale.com/install.sh | sh'
tailscale up \
  --authkey "${TAILSCALE_AUTH_KEY}" \
  --hostname "${NODE_HOSTNAME}" \
  --advertise-routes="${NODE_CIDR}" \
  --snat-subnet-routes=false \
  --accept-routes=true

# install nodeadm and join the eks cluster as a hybrid node
case "$(uname -m)" in
  x86_64) NODEADM_ARCH=amd64 ;;
  aarch64) NODEADM_ARCH=arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

retry curl -fsSL -o /usr/local/bin/nodeadm \
  "https://hybrid-assets.eks.amazonaws.com/releases/latest/bin/linux/${NODEADM_ARCH}/nodeadm"
chmod +x /usr/local/bin/nodeadm

retry nodeadm install "${K8S_VERSION}" --credential-provider ssm

mkdir -p /etc/eks
cat > /etc/eks/nodeConfig.yaml <<EOF
apiVersion: node.eks.aws/v1alpha1
kind: NodeConfig
spec:
  cluster:
    name: ${CLUSTER_NAME}
    region: ${AWS_REGION}
  hybrid:
    ssm:
      activationCode: ${SSM_ACTIVATION_CODE}
      activationId: ${SSM_ACTIVATION_ID}
  kubelet:
    flags:
      - --node-ip=${NODE_IP}
      - --node-labels=node.kubernetes.io/accelerator=nvidia,llm-inference=gpu-node
      - --register-with-taints=nvidia.com/gpu=present:NoSchedule
EOF
chmod 600 /etc/eks/nodeConfig.yaml

nodeadm init -c file:///etc/eks/nodeConfig.yaml
echo "hybrid gpu node bootstrap complete"
