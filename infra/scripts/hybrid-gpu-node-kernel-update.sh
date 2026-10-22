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

cat > "${UNATTENDED_UPGRADES_CONF}" <<'EOF'
// managed by hybrid-gpu-node: kernel and nvidia driver are upgraded by
// rerunning the node pipeline, never by unattended-upgrades
Unattended-Upgrade::Package-Blacklist {
  "linux-";
  "nvidia-";
  "libnvidia-";
};
EOF

retry "${APT_GET[@]}" update

# identifying between ga generic kernel from hwe generic kernel
GA_KERNEL_IMAGE="$(apt-cache depends linux-image-generic | awk '$1 == "Depends:" && $2 ~ /^linux-image-[0-9]/ && !found++ {print $2}')"
[ -n "${GA_KERNEL_IMAGE}" ] || fail "could not resolve the ga kernel linux-image-generic points at"
GA_KERNEL_SERIES="$(cut -d. -f1,2 <<<"${GA_KERNEL_IMAGE#linux-image-}")"
if [ "${KERNEL_SERIES}" = "${GA_KERNEL_SERIES}" ]; then
  KERNEL_TRACK="generic"
else
  KERNEL_TRACK="generic-hwe-${UBUNTU_VERSION}"
fi
echo "kernel flavour ${KERNEL_FLAVOUR}, series ${KERNEL_SERIES} (ga series ${GA_KERNEL_SERIES}), track ${KERNEL_TRACK}"

# the modules metapackage depends on the newest kernel abi that has prebuilt nvidia modules
MODULES_METAPACKAGE="linux-modules-nvidia-${NVIDIA_DRIVER_BRANCH}-server-open-${KERNEL_TRACK}"
package_available "${MODULES_METAPACKAGE}" ||
  fail "${MODULES_METAPACKAGE} not found for ubuntu ${UBUNTU_VERSION}; check driver branch ${NVIDIA_DRIVER_BRANCH} supports this release and that the restricted component and ${VERSION_CODENAME}-updates are enabled"

MODULES_PACKAGE_PREFIX="linux-modules-nvidia-${NVIDIA_DRIVER_BRANCH}-server-open-"
MODULES_PACKAGE="$(apt-cache depends "${MODULES_METAPACKAGE}" |
  awk -v prefix="${MODULES_PACKAGE_PREFIX}" '$1 == "Depends:" && index($2, prefix) == 1 && substr($2, length(prefix) + 1) ~ /^[0-9]/ && !found++ {print $2}')"
[ -n "${MODULES_PACKAGE}" ] || fail "could not resolve the kernel specific package that ${MODULES_METAPACKAGE} depends on"
TARGET_KERNEL="${MODULES_PACKAGE#"${MODULES_PACKAGE_PREFIX}"}"

# the prebuilt modules are pinned to one driver release through nvidia-kernel-common-<branch>... (>= version)
MODULES_DEPENDS="$(apt-cache show --no-all-versions "${MODULES_PACKAGE}" | sed -n 's/^Depends: //p')"
KERNEL_COMMON_PACKAGE="$(grep -oP "nvidia-kernel-common-${NVIDIA_DRIVER_BRANCH}[a-z-]*(?= \(>=)" <<<"${MODULES_DEPENDS}" | head -n1 || true)"
MODULES_DRIVER_VERSION="$(grep -oP "nvidia-kernel-common-${NVIDIA_DRIVER_BRANCH}[a-z-]* \(>= \K[^)]+" <<<"${MODULES_DEPENDS}" | head -n1 || true)"
[ -n "${MODULES_DRIVER_VERSION}" ] || fail "could not read the driver version ${MODULES_PACKAGE} was built against"
NVIDIA_DRIVER_VERSION="$(upstream_version "${MODULES_DRIVER_VERSION}")"

# the userspace packages must be the same release as the prebuilt kernel modules, 
# to avoid nvidia-smi fails with a version mismatch
HEADLESS_PACKAGE="nvidia-headless-no-dkms-${NVIDIA_DRIVER_BRANCH}-server-open"
UTILS_PACKAGE="nvidia-utils-${NVIDIA_DRIVER_BRANCH}-server"
for userspace_package in "${HEADLESS_PACKAGE}" "${UTILS_PACKAGE}" \
  ${KERNEL_COMMON_PACKAGE:+"${KERNEL_COMMON_PACKAGE}"}; do
  userspace_candidate="$(candidate_version "${userspace_package}")"
  if [ -z "${userspace_candidate}" ] || [ "${userspace_candidate}" = "(none)" ]; then
    fail "${userspace_package} is not available for ubuntu ${UBUNTU_VERSION}"
  fi
  if [ "$(upstream_version "${userspace_candidate}")" != "${NVIDIA_DRIVER_VERSION}" ]; then
    fail "${userspace_package} candidate ${userspace_candidate} does not match driver ${NVIDIA_DRIVER_VERSION} prebuilt for kernel ${TARGET_KERNEL}; the archive is probably mid update, retry later"
  fi
done

HEADLESS_VERSION="$(candidate_version "${HEADLESS_PACKAGE}")"
UTILS_VERSION="$(candidate_version "${UTILS_PACKAGE}")"

echo "newest driver for branch ${NVIDIA_DRIVER_BRANCH}: ${NVIDIA_DRIVER_VERSION}, prebuilt for kernel ${TARGET_KERNEL} (${MODULES_PACKAGE})"

KERNEL_PACKAGES=("linux-image-${TARGET_KERNEL}")
if package_available "linux-modules-extra-${TARGET_KERNEL}"; then
  KERNEL_PACKAGES+=("linux-modules-extra-${TARGET_KERNEL}")
fi
for kernel_package in "${KERNEL_PACKAGES[@]}"; do
  package_available "${kernel_package}" || fail "${kernel_package} is not available"
done

ALL_KERNEL_METAPACKAGES=()
for track in "generic" "generic-hwe-${UBUNTU_VERSION}"; do
  ALL_KERNEL_METAPACKAGES+=("linux-${track}" "linux-image-${track}" "linux-headers-${track}")
done

TRACK_METAPACKAGES=("linux-${KERNEL_TRACK}" "linux-image-${KERNEL_TRACK}" "linux-headers-${KERNEL_TRACK}")
if apt-cache depends "linux-image-${KERNEL_TRACK}" | awk '$1 == "Depends:" {print $2}' | grep -xF "linux-image-${TARGET_KERNEL}" >/dev/null; then
  for kernel_metapackage in "${TRACK_METAPACKAGES[@]}"; do
    if package_installed "${kernel_metapackage}"; then
      KERNEL_PACKAGES+=("${kernel_metapackage}")
    fi
  done
else
  echo "linux-image-${KERNEL_TRACK} does not point at ${TARGET_KERNEL} yet, leaving the kernel metapackages where they are"
fi

# installing the new kernal update holding anything unplanned
echo "installing ${KERNEL_PACKAGES[*]}"
apt-mark unhold "${ALL_KERNEL_METAPACKAGES[@]}" "linux-image-${TARGET_KERNEL}" "linux-modules-extra-${TARGET_KERNEL}" >/dev/null 2>&1 || true
retry apt_install "${KERNEL_PACKAGES[@]}"


# boot safty check. most of the time not needed.
if [ ! -s "/boot/initrd.img-${TARGET_KERNEL}" ] && command -v update-initramfs >/dev/null; then
  update-initramfs -c -k "${TARGET_KERNEL}"
fi
[ -s "/boot/initrd.img-${TARGET_KERNEL}" ] ||
  fail "no initrd was generated for ${TARGET_KERNEL} (is initramfs-tools installed?), the node would not boot"

# freeze the target kernel and every installed kernel metapackage
HOLD_PACKAGES=()
for kernel_package in "linux-image-${TARGET_KERNEL}" "linux-modules-extra-${TARGET_KERNEL}" "${ALL_KERNEL_METAPACKAGES[@]}"; do
  if package_installed "${kernel_package}"; then
    HOLD_PACKAGES+=("${kernel_package}")
  fi
done
apt-mark hold "${HOLD_PACKAGES[@]}"

# pinning grub to the target kernel.
NEWEST_KERNEL="$(linux-version list | linux-version sort | tail -n1)"
rm -f "${GRUB_OVERRIDE}"
if [ "${NEWEST_KERNEL}" != "${TARGET_KERNEL}" ]; then
  echo "newer kernel ${NEWEST_KERNEL} is installed, pinning grub to ${TARGET_KERNEL}"
  update-grub
  entry_id="$(grep -oP "^\s*menuentry '[^']*\Q${TARGET_KERNEL}\E'.*\\\$menuentry_id_option '\K[^']+" /boot/grub/grub.cfg | head -n1 || true)"
  [ -n "${entry_id}" ] || fail "could not find the grub entry for ${TARGET_KERNEL}"
  submenu_id="$(grep -oP "^submenu 'Advanced options for [^']*'.*\\\$menuentry_id_option '\K[^']+" /boot/grub/grub.cfg | head -n1 || true)"
  mkdir -p "$(dirname "${GRUB_OVERRIDE}")"
  echo "GRUB_DEFAULT=\"${submenu_id:+${submenu_id}>}${entry_id}\"" > "${GRUB_OVERRIDE}"
fi
update-grub

# state file
mkdir -p "$(dirname "${STATE_FILE}")"
cat > "${STATE_FILE}.tmp" <<EOF
UBUNTU_VERSION=${UBUNTU_VERSION}
KERNEL_TRACK=${KERNEL_TRACK}
TARGET_KERNEL=${TARGET_KERNEL}
NVIDIA_DRIVER_BRANCH=${NVIDIA_DRIVER_BRANCH}
NVIDIA_DRIVER_VERSION=${NVIDIA_DRIVER_VERSION}
NVIDIA_MODULES_PACKAGE=${MODULES_PACKAGE}
NVIDIA_HEADLESS_PACKAGE=${HEADLESS_PACKAGE}
NVIDIA_HEADLESS_VERSION=${HEADLESS_VERSION}
NVIDIA_UTILS_PACKAGE=${UTILS_PACKAGE}
NVIDIA_UTILS_VERSION=${UTILS_VERSION}
EOF
mv "${STATE_FILE}.tmp" "${STATE_FILE}"

if [ "${RUNNING_KERNEL}" = "${TARGET_KERNEL}" ]; then
  echo "already running kernel ${TARGET_KERNEL}"
else
  echo "kernel ${TARGET_KERNEL} installed, the driver stage reboots into it"
fi