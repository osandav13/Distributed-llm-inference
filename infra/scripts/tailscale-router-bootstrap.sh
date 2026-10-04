#!/bin/bash
set -euo pipefail

TIALSCALE_AUTH_KEY="__TIALSCALE_AUTH_KEY__"
ADVERTISED_ROUTES="__ADVERTISED_ROUTES__"

MAX_INSTALL_ATTEMPTS=5
INSTALL_BACKOFF_SECONDS=5

# install tailscale with retries and exponential backoff
attempt=1
until curl -fsSL https://tailscale.com/install.sh | sh; do
  if [ "${attempt}" -ge "${MAX_INSTALL_ATTEMPTS}" ]; then
    echo "tailscale install failed after ${attempt} attempts, giving up" >&2
    exit 1
  fi
  echo "tailscale install attempt ${attempt}/${MAX_INSTALL_ATTEMPTS} failed, retrying in ${INSTALL_BACKOFF_SECONDS}s" >&2
  sleep "${INSTALL_BACKOFF_SECONDS}"
  attempt=$((attempt + 1))
  INSTALL_BACKOFF_SECONDS=$((INSTALL_BACKOFF_SECONDS * 2))
done

echo 'net.ipv4.ip_forward = 1' | sudo tee -a /etc/sysctl.d/99-tailscale.conf
echo 'net.ipv6.conf.all.forwarding = 1' | sudo tee -a /etc/sysctl.d/99-tailscale.conf

sudo sysctl -p /etc/sysctl.d/99-tailscale.conf

sudo tailscale up --authkey ${TIALSCALE_AUTH_KEY} --advertise-routes=${ADVERTISED_ROUTES} --snat-subnet-routes=false --hostname tailscale-router --accept-routes=true
