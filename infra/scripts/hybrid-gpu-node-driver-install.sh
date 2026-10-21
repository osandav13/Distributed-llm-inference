#!/bin/bash
# stage 2 of 2: installs the prebuilt, signed nvidia datacenter driver
# (headless, open kernel modules, no dkms) for the kernel the kernel stage
# picked, then reboots into that kernel so the module loads.
#
# exit codes:
#   0                        driver already installed and loaded on the target kernel
#   REBOOT_EXIT_CODE (100)   driver installed and a reboot is scheduled
#   anything else            failure
set -euo pipefail
exec > >(tee -a /var/log/hybrid-gpu-node-driver-install.log) 2>&1

REBOOT_EXIT_CODE=100
STATE_FILE=/var/lib/hybrid-gpu-node/nvidia-kernel.env
GRUB_OVERRIDE=/etc/default/grub.d/99-hybrid-gpu-node-kernel.cfg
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

package_installed() {
  [ "$(dpkg-query -W -f='${db:Status-Status}' "$1" 2>/dev/null)" = "installed" ]
}

installed_version() {
  dpkg-query -W -f='${Version}' "$1" 2>/dev/null || true
}

apt_install() {
  if [ -n "$(dpkg --audit 2>/dev/null)" ]; then
    echo "dpkg has unfinished work, running dpkg --configure -a" >&2
    dpkg --configure -a || return 1
  fi
  "${APT_GET[@]}" install --no-install-recommends "$@"
}

[ -r "${STATE_FILE}" ] || fail "${STATE_FILE} not found, run the kernel stage first"
# shellcheck source=/dev/null
. "${STATE_FILE}"
for state_var in TARGET_KERNEL NVIDIA_DRIVER_BRANCH NVIDIA_DRIVER_VERSION NVIDIA_MODULES_PACKAGE \
  NVIDIA_HEADLESS_PACKAGE NVIDIA_HEADLESS_VERSION NVIDIA_UTILS_PACKAGE NVIDIA_UTILS_VERSION; do
  [ -n "${!state_var:-}" ] || fail "${state_var} is missing from ${STATE_FILE}, rerun the kernel stage"
done

RUNNING_KERNEL="$(uname -r)"
echo "running kernel ${RUNNING_KERNEL}, target kernel ${TARGET_KERNEL}, driver ${NVIDIA_DRIVER_VERSION}"

DRIVER_PACKAGES=(
  "${NVIDIA_HEADLESS_PACKAGE}=${NVIDIA_HEADLESS_VERSION}"
  "${NVIDIA_MODULES_PACKAGE}"
  "${NVIDIA_UTILS_PACKAGE}=${NVIDIA_UTILS_VERSION}"
)
HOLD_PACKAGES=("${NVIDIA_HEADLESS_PACKAGE}" "${NVIDIA_MODULES_PACKAGE}" "${NVIDIA_UTILS_PACKAGE}")

# if the driver is already installed and latest kernel running
LOADED_DRIVER_VERSION="$(cat /sys/module/nvidia/version 2>/dev/null || true)"
if [ "${RUNNING_KERNEL}" = "${TARGET_KERNEL}" ] &&
  [ "${LOADED_DRIVER_VERSION}" = "${NVIDIA_DRIVER_VERSION}" ] &&
  [ "$(installed_version "${NVIDIA_HEADLESS_PACKAGE}")" = "${NVIDIA_HEADLESS_VERSION}" ] &&
  [ "$(installed_version "${NVIDIA_UTILS_PACKAGE}")" = "${NVIDIA_UTILS_VERSION}" ] &&
  package_installed "${NVIDIA_MODULES_PACKAGE}"; then
  apt-mark hold "${HOLD_PACKAGES[@]}" >/dev/null
  echo "driver ${NVIDIA_DRIVER_VERSION} already installed and loaded on ${TARGET_KERNEL}, nothing to do"
  exit 0
fi

# the reboot at the end must land on the target kernel: either it is the
# newest installed kernel, or the kernel stage pinned grub to it
package_installed "linux-image-${TARGET_KERNEL}" || fail "linux-image-${TARGET_KERNEL} is not installed, rerun the kernel stage"
NEWEST_KERNEL="$(linux-version list | linux-version sort | tail -n1)"
if [ "${NEWEST_KERNEL}" != "${TARGET_KERNEL}" ] &&
  ! grep -qF -- "-${TARGET_KERNEL}-" "${GRUB_OVERRIDE}" 2>/dev/null; then
  fail "newest installed kernel is ${NEWEST_KERNEL} and grub is not pinned to ${TARGET_KERNEL}, rerun the kernel stage"
fi

retry "${APT_GET[@]}" update

# simulate the package list before installing. checking for dkms headers to verify 
# prebuilt packages. fail if not
echo "planning install of ${DRIVER_PACKAGES[*]}"
INSTALL_PLAN="$("${APT_GET[@]}" -s install --no-install-recommends --allow-change-held-packages "${DRIVER_PACKAGES[@]}")" ||
  fail "apt can't resolve ${DRIVER_PACKAGES[*]}:"$'\n'"${INSTALL_PLAN:-}"
UNWANTED="$(grep -E '^Inst (dkms |nvidia-dkms-|linux-headers-|xserver-xorg|libnvidia-gl-)' <<<"${INSTALL_PLAN}" || true)"
[ -z "${UNWANTED}" ] || fail "refusing to install, apt would pull in:"$'\n'"${UNWANTED}"
grep -E '^Remv ' <<<"${INSTALL_PLAN}" | sed 's/^/will remove: /' || true

# unhold packages list and install the package list
apt-mark unhold "${HOLD_PACKAGES[@]}" >/dev/null 2>&1 || true
retry apt_install "${DRIVER_PACKAGES[@]}"
apt-mark hold "${HOLD_PACKAGES[@]}"

# cheking for leftover nvidia dkms driver 
LEFTOVER_DKMS="$(dpkg-query -W -f='${Package} ${db:Status-Status}\n' 'nvidia-dkms-*' 2>/dev/null | awk '$2 == "installed" {print $1}' || true)"
[ -z "${LEFTOVER_DKMS}" ] || fail "dkms nvidia driver still installed (${LEFTOVER_DKMS//$'\n'/ }), purge it and rerun"

# check what the target kernel will actually load on boot: the prebuilt
# module of the expected release, not a dkms build
MODULE_FILE="$(modinfo -k "${TARGET_KERNEL}" -F filename nvidia 2>/dev/null || true)"
MODULE_VERSION="$(modinfo -k "${TARGET_KERNEL}" -F version nvidia 2>/dev/null || true)"
[ -n "${MODULE_FILE}" ] || fail "no nvidia module found for kernel ${TARGET_KERNEL} after install"
case "${MODULE_FILE}" in
  */updates/dkms/*) fail "kernel ${TARGET_KERNEL} would load a dkms built module (${MODULE_FILE})" ;;
esac
[ "${MODULE_VERSION}" = "${NVIDIA_DRIVER_VERSION}" ] ||
  fail "kernel ${TARGET_KERNEL} would load nvidia ${MODULE_VERSION}, expected ${NVIDIA_DRIVER_VERSION}"
echo "kernel ${TARGET_KERNEL} will load ${MODULE_FILE} (${MODULE_VERSION})"

# keeps the gpu initialised between jobs instead of re-initialising it every
# time the last process using it exits
if systemctl cat nvidia-persistenced.service >/dev/null 2>&1; then
  systemctl enable nvidia-persistenced.service
fi

# reboot the node and send the reboot exit code
systemd-run --on-active=5 --unit="hybrid-gpu-node-driver-reboot-$(date +%s)" /bin/systemctl reboot
echo "driver ${NVIDIA_DRIVER_VERSION} installed for kernel ${TARGET_KERNEL}, rebooting in 5s"
exit "${REBOOT_EXIT_CODE}"