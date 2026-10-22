#!/bin/bash
# stage 1 of 2: moves the gpu node onto the newest generic (ga or hwe) kernel
# that ubuntu ships prebuilt nvidia modules for
# (linux-modules-nvidia-<branch>-server-open-<kernel>), makes grub boot it, and
# records the exact packages the driver stage installs in STATE_FILE.
#
# exit codes:
#   0              target kernel installed (or already present) and state written
#   anything else  failure
set -euo pipefail
exec > >(tee -a /var/log/hybrid-gpu-node-kernel-update.log) 2>&1

NVIDIA_DRIVER_BRANCH="__NVIDIA_DRIVER_BRANCH__"

STATE_FILE=/var/lib/hybrid-gpu-node/nvidia-kernel.env
GRUB_OVERRIDE=/etc/default/grub.d/99-hybrid-gpu-node-kernel.cfg
UNATTENDED_UPGRADES_CONF=/etc/apt/apt.conf.d/51-hybrid-gpu-node-no-auto-upgrade
MAX_ATTEMPTS=5

export DEBIAN_FRONTEND=noninteractive
export NEEDRESTART_MODE=a
APT_GET=(apt-get -y -o DPkg::Lock::Timeout=300)

retry() {
  local attempt=1 backoff=5
  until "$@"; do
    if [ "${attempt}" -ge "${MAX_ATTEMPTS}" ]; then
      echo "'$*' failed after ${attempt} attempts, giving up" >&2
      return 1
    fi
    echo "'$*' attempt ${attempt}/${MAX_ATTEMPTS} failed, retrying in ${backoff}s" >&2
    sleep "${backoff}"
    attempt=$((attempt + 1))
    backoff=$((backoff * 2))
  done
}

fail() {
  echo "$*" >&2
  exit 1
}

package_available() {
  apt-cache show --no-all-versions "$1" >/dev/null 2>&1
}

package_installed() {
  [ "$(dpkg-query -W -f='${db:Status-Status}' "$1" 2>/dev/null)" = "installed" ]
}

candidate_version() {
  apt-cache policy "$1" | awk '/Candidate:/ {print $2}'
}

upstream_version() {
  local version="${1#*:}"
  echo "${version%%-*}"
}

apt_install() {
  if [ -n "$(dpkg --audit 2>/dev/null)" ]; then
    echo "dpkg has unfinished work, running dpkg --configure -a" >&2
    dpkg --configure -a || return 1
  fi
  "${APT_GET[@]}" install --no-install-recommends "$@"
}

case "${NVIDIA_DRIVER_BRANCH}" in
  '' | *[!0-9]*) fail "nvidiaGPUDriverBranch must be a driver branch number like 580, got '${NVIDIA_DRIVER_BRANCH}'" ;;
esac

# getting host ubuntu release
. /etc/os-release
[ "${ID}" = "ubuntu" ] || fail "unsupported distribution '${ID}', only ubuntu is supported"
UBUNTU_VERSION="${VERSION_ID}"
RUNNING_KERNEL="$(uname -r)"
echo "host is ubuntu ${UBUNTU_VERSION} (${VERSION_CODENAME}) running kernel ${RUNNING_KERNEL}"

# extracting kernel flavour. ga generic and generic hwe are handled. Other flavour type
# (aws, azure, nvidia, lowlatency etc.) are not handled and will fail.
KERNEL_FLAVOUR="$(sed -E 's/^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+-//' <<<"${RUNNING_KERNEL}")"
KERNEL_SERIES="$(cut -d. -f1,2 <<<"${RUNNING_KERNEL}")"
if [ "${KERNEL_FLAVOUR}" != "generic" ]; then
  fail "can't update the '${KERNEL_FLAVOUR}' kernel flavour (${RUNNING_KERNEL}), only generic and hwe kernels are supported"
fi
