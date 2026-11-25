#!/usr/bin/env bash
# Build a UML guest and its initramfs from the configuration fragments of a
# target. The targets are:
#   invirtio      the driver guest that invirtio install takes, with the
#                 drivers and VDUSE backends of the WiFi and Ethernet
#                 guests, and the WiFi firmware. invirtio picks the backend
#                 for each device when it starts the device's guest.
#   blk-test      the guest that invirtio-test test-blk runs under the
#                 launcher, which serves a ramdisk.
#   blk-test-ubd  the guest that invirtio-test test-blk runs without the
#                 sandbox, which serves a ubd disk backed by a host file.
#   blk-bench     the guest that invirtio-test bench-blk runs, with and
#                 without the sandbox, which serves its own null_blk.
#   net-test      the guest that invirtio-test test-net runs, which exports
#                 one end of a veth pair, or a port of the X710 or I226-V.
#   wlan-test     the guest that invirtio-test test-wlan runs, which exports
#                 a mac80211_hwsim radio and runs access points on three
#                 others.
#   amdgpu        the guest that invirtio-test test-gpu runs, which drives
#                 the MS-A2's iGPU or the Radeon PRO W6400 with firmware
#                 from linux-firmware and exports a render node as a
#                 virtio-gpu device.
#   invirtio-gpu  the guest of GPUs that invirtio install -gpu-guest takes,
#                 the amdgpu guest with the driver guest's init.
#   input         the guest of USB controllers that invirtio install
#                 -input-guest takes, which exports the keyboards and mice
#                 behind an xHCI controller as virtio-input devices and its
#                 disks as virtio-blk devices, with the driver guest's init.
#   input-test    the input guest with uinput and a test program as its
#                 init, which creates input devices without a controller,
#                 and which invirtio-test test-input runs.
#   storage-test  the input guest with a mass storage gadget on dummy_hcd
#                 and a test script as its init, which gives it USB disks
#                 without a controller, and which invirtio-test
#                 test-storage runs.
#
# usage: invirtio-build-guest.sh [-H] [-t <target>] [<build dir>]
#
# With -H, the guest is built with Clang and the hardening of
# configs/hardening.config: shadow stacks (CET), kCFI and memory protection
# keys (MPK).
#
# The default target is invirtio, and the default build directory is
# linux-uml/build-<target>, or linux-uml/build-<target>-hardened with -H.
# The initramfs goes to <build dir>/initramfs/initramfs.cpio, where invirtio
# install and invirtio-test look.

set -euo pipefail

# The tools that the test guests take are in sbin, which a user's PATH can
# leave out.
export PATH=$PATH:/usr/sbin:/sbin
ROOT=$(realpath "$(dirname "$0")/..")
SRC=$ROOT/linux-uml/linux
CONFIGS=$ROOT/configs

TARGET=invirtio
HARDEN=
while getopts Ht:h opt; do
    case $opt in
    H) HARDEN=1 ;;
    t) TARGET=$OPTARG ;;
    *) sed -n '2,/^$/s/^# \{0,1\}//p' "$0" >&2; exit 2 ;;
    esac
done
shift $((OPTIND - 1))

case $TARGET in
invirtio)
    FRAGMENTS=(driver-guest wlan-guest net-guest)
    INITRAMFS=(-d mt7921e -d cfg80211 -i "$ROOT/scripts/invirtio-guest-init")
    ;;
blk-test)
    FRAGMENTS=(driver-guest blk-test)
    INITRAMFS=()
    ;;
blk-test-ubd)
    FRAGMENTS=(driver-guest blk-test blk-test-ubd)
    INITRAMFS=()
    ;;
blk-bench)
    FRAGMENTS=(driver-guest blk-bench)
    INITRAMFS=()
    ;;
net-test)
    FRAGMENTS=(driver-guest net-guest net-test lockdep)
    INITRAMFS=(-i "$ROOT/scripts/net-test-init" -b "$(command -v iperf3)"
               -b "$(command -v ip)")
    ;;
wlan-test)
    FRAGMENTS=(driver-guest wlan-guest wlan-hwsim lockdep)
    INITRAMFS=(-i "$ROOT/scripts/wlan-hwsim-init" -d cfg80211
               -b "$(command -v hostapd)" -b "$(command -v iperf3)"
               -b "$(command -v iw)")
    ;;
amdgpu | invirtio-gpu)
    FRAGMENTS=(driver-guest amdgpu-guest)
    if [ "$TARGET" = amdgpu ]; then
        INITRAMFS=(-i "$ROOT/scripts/amdgpu-guest-init")
    else
        INITRAMFS=(-i "$ROOT/scripts/invirtio-guest-init")
    fi
    [ -d "$ROOT/linux-firmware/amdgpu" ] ||
        { echo "${0##*/}: no linux-firmware, run ./download.sh" >&2; exit 1; }
    INITRAMFS+=(-F "$ROOT/linux-firmware")
    for f in gc_10_3_6_{ce,me,mec,mec2,pfp,rlc} psp_13_0_5_{toc,ta,asd} \
             sdma_5_2_6 dcn_3_1_5_dmcub vcn_3_1_2 \
             beige_goby_{ce,me,mec,mec2,pfp,rlc,sdma,smc,sos,ta,dmcub,vcn}; do
        INITRAMFS+=(-f "amdgpu/$f.bin")
    done
    ;;
input)
    FRAGMENTS=(driver-guest input-guest)
    INITRAMFS=(-i "$ROOT/scripts/invirtio-guest-init")
    ;;
input-test)
    FRAGMENTS=(driver-guest input-guest input-test)
    INITRAMFS=(-i "$ROOT/build/input-guest-test")
    make -C "$ROOT/testprogs" OUT="$ROOT/build" "$ROOT/build/input-guest-test"
    ;;
storage-test)
    FRAGMENTS=(driver-guest input-guest storage-test)
    INITRAMFS=(-i "$ROOT/testprogs/storage-guest-test.sh")
    ;;
*)
    echo "${0##*/}: unknown target $TARGET" >&2
    exit 2
    ;;
esac

MAKE_ARGS=(ARCH=um)
SUFFIX=
if [ -n "$HARDEN" ]; then
    FRAGMENTS+=(hardening)
    MAKE_ARGS+=(CC=clang)
    SUFFIX=-hardened
fi

OUT=$(realpath -m "${1:-$ROOT/linux-uml/build-$TARGET$SUFFIX}")
PATHS=()
for f in "${FRAGMENTS[@]}"; do
    PATHS+=("$CONFIGS/$f.config")
done

make -C "$SRC" "${MAKE_ARGS[@]}" O="$OUT" x86_64_defconfig
(cd "$SRC" && ARCH=um scripts/kconfig/merge_config.sh -m -O "$OUT" \
    "$OUT/.config" "${PATHS[@]}")
make -C "$SRC" "${MAKE_ARGS[@]}" O="$OUT" olddefconfig
# An option whose dependencies are not met drops out quietly, such as a
# hardening option that the compiler lacks.
CHECK=()
[ -n "$HARDEN" ] && CHECK+=("$CONFIGS/hardening.config")
[[ " ${FRAGMENTS[*]} " == *" input-guest "* ]] && CHECK+=("$CONFIGS/input-guest.config")
for f in "${CHECK[@]}"; do
    grep '^CONFIG_' "$f" | while read -r line; do
        grep -qx "$line" "$OUT/.config" ||
            { echo "${0##*/}: $line did not take effect" >&2; exit 1; }
    done || exit 1
done
make -C "$SRC" "${MAKE_ARGS[@]}" O="$OUT" -j"$(nproc)"
"$ROOT/scripts/mkinitramfs.sh" "${INITRAMFS[@]}" "$OUT" "$OUT/initramfs"
