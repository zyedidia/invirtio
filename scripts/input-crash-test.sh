#!/usr/bin/env bash
# Find out what reset the host when the input guest took 0000:01:00.4, without
# changing anything that outlives a reboot. Run as root from an SSH session,
# since the controller's keyboard and mouse go to the guest:
#
#   sudo scripts/input-crash-test.sh A   # the guest drives the controller,
#                                        # and exports nothing to the host
#   sudo scripts/input-crash-test.sh B   # the same, and exports the input
#                                        # devices, with SysRq off
#   sudo scripts/input-crash-test.sh R   # no guest: the host's xhci_hcd lets
#                                        # go, and the kernel resets the
#                                        # controller once, through D3hot
#   sudo scripts/input-crash-test.sh N   # like A, but the controller never
#                                        # leaves D0: vfio-pci does not put
#                                        # it in D3hot when idle, and its
#                                        # reset is disabled
#   sudo scripts/input-crash-test.sh C   # like A, but the controller may not
#                                        # go to D3cold, which cuts its power
#   sudo scripts/input-crash-test.sh H   # like A, but vfio-pci does not put
#                                        # the controller in D3hot when idle,
#                                        # and its reset stays
#   sudo scripts/input-crash-test.sh L   # no guest: read the controller's USB
#                                        # Legacy Support registers, through
#                                        # which the firmware hands it over,
#                                        # with xhci_hcd bound, after it lets
#                                        # go, and after a reset
#   sudo scripts/input-crash-test.sh E   # the launcher keeps the
#                                        # controller in D0 and does not reset
#                                        # it (-d ...,d0,noreset), and the
#                                        # guest exports the input devices,
#                                        # with SysRq off
#
# RUN_SECONDS sets how long the guest runs (default 60), and RESTART=1 makes
# the launcher restart a guest that dies (-r), for hotplug and guest-crash
# tests during phase E.
#
# The kernel log and the guest's console go to /var/tmp/invirtio-crash with
# synchronous writes, so they survive an instant reset. The launcher runs
# directly, not as a service, and the udev rule that attaches the devices in
# phases B and E lives in /run. At the end, the controller goes back to xhci_hcd and
# SysRq to its old setting. After a reset, nothing of the test is left.

set -uo pipefail

ADDR=${ADDR:-0000:01:00.4}
PHASE=${1:-}
ROOT=$(realpath "$(dirname "$0")/..")
GUEST=$ROOT/linux-uml/build-input
OUT=/var/tmp/invirtio-crash
RUN_SECONDS=${RUN_SECONDS:-60}
PREFIX=crashtest

die() { echo "input-crash-test: $*" >&2; exit 1; }

case $PHASE in
A | B | R | N | C | H | L | E) ;;
*) sed -n '2,41s/^# \{0,1\}//p' "$0" >&2; exit 2 ;;
esac
[ "$(id -u)" = 0 ] || die "run as root"
# sudo drops SSH_CONNECTION, so an sshd among the ancestors marks an SSH
# session.
from_ssh() {
    local pid=$$ comm
    while [ "$pid" -gt 1 ]; do
        comm=$(cat /proc/$pid/comm 2>/dev/null) || return 1
        case $comm in sshd*) return 0 ;; esac
        pid=$(awk '{print $4}' /proc/$pid/stat 2>/dev/null) || return 1
    done
    return 1
}
from_ssh || die "run from an SSH session: the controller's keyboard and mouse go away during the test"
[ -e "$GUEST/linux" ] || die "$GUEST/linux is missing, build it with scripts/invirtio-build-guest.sh -t input"
[ -e /sys/bus/pci/devices/$ADDR ] || die "no PCI device $ADDR"
if grep -qs "\"$ADDR\"" /run/invirtio/devices/*.json; then
    die "invirtio has $ADDR enabled, disable it first"
fi

mkdir -p "$OUT"
LOG=$OUT/$PHASE-$(date +%H%M%S)
echo "Logs: $LOG-*.log"

# Every write is synchronous, so the files survive an instant reset.
synclog() { dd of="$1" oflag=sync,append conv=notrunc status=none; }

lspci -vvv -s "$ADDR" > "$LOG-lspci-before.txt" 2>&1
sync

# dmesg writes each message as it comes when stdbuf makes its output line
# buffered, so no buffer holds back the last messages, as a pipe otherwise
# does. They also go to the terminal, which an SSH session carries to the
# other machine as they come, so that its scrollback keeps them even when the
# host resets before they reach the disk.
stdbuf -oL dmesg --follow-new --time-format iso 2>&1 | sed -u 's/^/host: /' |
    tee -a /dev/stderr | synclog "$LOG-kmsg.log" &
KMSG=$!

OLD_SYSRQ=$(cat /proc/sys/kernel/sysrq)
modprobe vfio-pci
OLD_IDLE_D3=$(cat /sys/module/vfio_pci/parameters/disable_idle_d3)
OLD_D3COLD=$(cat /sys/bus/pci/devices/$ADDR/d3cold_allowed)
restore() {
    echo "Restoring"
    [ -n "${LAUNCHER:-}" ] && kill -TERM "$LAUNCHER" 2>/dev/null && sleep 5
    pkill -KILL -f "invirtio-launch.*$ADDR" 2>/dev/null
    rm -f /run/udev/rules.d/90-invirtio-crashtest.rules
    udevadm control --reload 2>/dev/null
    echo "$OLD_SYSRQ" > /proc/sys/kernel/sysrq
    echo "$OLD_IDLE_D3" > /sys/module/vfio_pci/parameters/disable_idle_d3
    # Give the controller back to the host's driver, with its resets. The
    # unbind waits until the guest's files of the device are closed, since
    # vfio-pci resets it when the last one is.
    p=/sys/bus/pci/devices/$ADDR
    echo "$OLD_D3COLD" > $p/d3cold_allowed
    if [ "$(basename "$(readlink $p/driver)")" = vfio-pci ]; then
        echo "$ADDR" > /sys/bus/pci/drivers/vfio-pci/unbind
    fi
    echo default > $p/reset_method
    echo > $p/driver_override
    echo "$ADDR" > /sys/bus/pci/drivers_probe
    sleep 2
    echo "$ADDR now has $(basename "$(readlink $p/driver)")"
    kill "$KMSG" 2>/dev/null
    pkill -f "dmesg --follow-new --time-format iso" 2>/dev/null
    sync
}
trap restore EXIT

p=/sys/bus/pci/devices/$ADDR

# Print the xHCI USB Legacy Support capability: USBLEGSUP holds the BIOS and
# OS ownership semaphores, and USBLEGCTLSTS the SMI enables and events. Only
# reads, through BAR 0.
legacy() {
    echo "$1: command register $(setpci -s "$ADDR" COMMAND)"
    python3 - "$p/resource0" "$1" <<'PY'
import mmap, os, struct, sys
try:
    fd = os.open(sys.argv[1], os.O_RDWR | os.O_SYNC)
    m = mmap.mmap(fd, 0x10000, mmap.MAP_SHARED, mmap.PROT_READ)
except OSError as e:
    # With CONFIG_IO_STRICT_DEVMEM, a BAR that a driver holds cannot be mapped.
    print(f"{sys.argv[2]}: cannot map BAR 0: {e}")
    sys.exit(0)
r32 = lambda o: struct.unpack_from("<I", m, o)[0]
hcc = r32(0x10)
off = (hcc >> 16) << 2
print(f"{sys.argv[2]}: HCCPARAMS1 {hcc:#010x}, extended capabilities at {off:#x}")
for _ in range(64):
    if not off or off >= 0x10000:
        break
    cap = r32(off)
    if cap == 0xffffffff:
        print(f"{sys.argv[2]}: registers read as all ones, memory decoding is off")
        break
    if cap & 0xff == 1:
        ctl = r32(off + 4)
        print(f"{sys.argv[2]}: USBLEGSUP {cap:#010x} (BIOS owned {cap >> 16 & 1}, OS owned {cap >> 24 & 1})")
        print(f"{sys.argv[2]}: USBLEGCTLSTS {ctl:#010x} (SMI enables {ctl & 0xe011:#06x}, SMI events {ctl >> 16 & 0xe011:#06x})")
        break
    nxt = cap >> 8 & 0xff
    off = off + (nxt << 2) if nxt else 0
else:
    print(f"{sys.argv[2]}: no USB Legacy Support capability")
PY
}

if [ "$PHASE" = L ]; then
    legacy "with xhci_hcd" | synclog "$LOG-steps.log"
    echo "$ADDR" > /sys/bus/pci/drivers/xhci_hcd/unbind
    sleep 2
    # A driver's removal can turn memory decoding off, which the reads need.
    setpci -s "$ADDR" COMMAND=0002:0002
    legacy "after unbind" | synclog "$LOG-steps.log"
    echo 1 > $p/reset
    sleep 2
    setpci -s "$ADDR" COMMAND=0002:0002
    legacy "after reset" | synclog "$LOG-steps.log"
    echo
    cat "$LOG-steps.log"
    echo
    echo "Phase L done. Logs: $LOG-*.log"
    exit 0
fi

if [ "$PHASE" = R ]; then
    echo "Phase R: xhci_hcd lets go of $ADDR, then the kernel resets it ($(cat $p/reset_method))"
    sync
    echo "$ADDR" > /sys/bus/pci/drivers/xhci_hcd/unbind
    sleep 2
    echo "power state before the reset: $(cat $p/power_state)" | synclog "$LOG-steps.log"
    echo 1 > $p/reset
    sleep 2
    echo "power state after the reset: $(cat $p/power_state)" | synclog "$LOG-steps.log"
    cat "$LOG-steps.log"
    echo
    echo "Phase R survived the reset. Logs: $LOG-*.log"
    exit 0
fi

args=(-u nobody -t 20 -b -d "$ADDR" -s "$OUT/mconsole"
      -i "$GUEST/initramfs/initramfs.cpio")
[ "${RESTART:-0}" = 1 ] && args=(-r "${args[@]}")
# vfio-pci takes disable_idle_d3 when it binds the device, so the other
# devices that it has keep theirs.
if [ "$PHASE" = N ] || [ "$PHASE" = H ]; then
    echo 1 > /sys/module/vfio_pci/parameters/disable_idle_d3
fi
if [ "$PHASE" = N ]; then
    echo > $p/reset_method
fi
if [ "$PHASE" = E ]; then
    for j in "${!args[@]}"; do
        [ "${args[$j]}" = "$ADDR" ] && args[$j]="$ADDR,d0,noreset"
    done
fi
if [ "$PHASE" = C ]; then
    echo 0 > $p/d3cold_allowed
fi
if [ "$PHASE" = B ] || [ "$PHASE" = E ]; then
    # Without SysRq, no key combination from the exported keyboard can
    # reboot the host.
    echo 0 > /proc/sys/kernel/sysrq
    mkdir -p /run/udev/rules.d
    sed "s/ATTR{device_id}==\"18\"/KERNEL==\"$PREFIX.*\", ATTR{device_id}==\"18\"/" \
        "$ROOT/configs/udev/90-invirtio-input.rules" > /run/udev/rules.d/90-invirtio-crashtest.rules
    udevadm control --reload
    modprobe -a vduse vdpa virtio_vdpa virtio_input
    args+=(-e "input,$PREFIX")
fi
args+=("$GUEST/linux" mem=128M)

echo "Phase $PHASE: the guest takes $ADDR for $RUN_SECONDS seconds"
sync
setsid stdbuf -o0 -e0 "$ROOT/build/invirtio-launch" "${args[@]}" < /dev/null 2>&1 |
    sed -u -e '/channel type which is configured out\|setup_one_line failed/d' -e 's/^/guest: /' |
    tee -a /dev/stderr | synclog "$LOG-guest.log" &
sleep 1
# The guest's init is a newer process with the launcher's command line.
LAUNCHER=$(pgrep -o -f "invirtio-launch.*$ADDR")

# In phase E, count the events that reach the host's input devices for the
# exported devices, by type, without recording which keys are pressed.
if [ "$PHASE" = E ]; then
    python3 - "$PREFIX" "$RUN_SECONDS" > "$LOG-host-events.txt" 2>&1 <<'PY' &
import glob, os, select, struct, sys, time
prefix, seconds = sys.argv[1], int(sys.argv[2])
end = time.time() + seconds - 3
fds, counts = {}, []
EV = {0: "syn", 1: "key", 2: "rel", 3: "abs", 4: "msc"}
while time.time() < end:
    for node in glob.glob(f"/sys/bus/vdpa/devices/{prefix}.*/virtio*/input/input*/event*"):
        dev = "/dev/input/" + os.path.basename(node)
        if any(c["dev"] == dev for c in fds.values()):
            continue
        try:
            fd = os.open(dev, os.O_RDONLY | os.O_NONBLOCK)
        except OSError:
            continue
        name = open(os.path.join(os.path.dirname(node), "name")).read().strip()
        fds[fd] = {"dev": dev, "name": name, "key presses": 0, "key releases": 0, "rel": 0, "other": 0}
        counts.append(fds[fd])
        print(f"reading {dev}: {name}", flush=True)
    r, _, _ = select.select(list(fds), [], [], 0.5)
    for fd in r:
        try:
            data = os.read(fd, 24 * 64)
        except OSError:
            os.close(fd)
            del fds[fd]
            continue
        c = fds[fd]
        for off in range(0, len(data) - 23, 24):
            typ, code, value = struct.unpack_from("<HHi", data, off + 16)
            if typ == 1 and value == 1:
                c["key presses"] += 1
            elif typ == 1 and value == 0:
                c["key releases"] += 1
            elif typ == 2:
                c["rel"] += 1
            elif typ not in (0, 4):
                c["other"] += 1
for c in counts:
    print(f"{c['dev']} {c['name']}: {c['key presses']} key presses, {c['key releases']} releases, {c['rel']} mouse movements, {c['other']} other")
PY
fi

for ((i = 0; i < RUN_SECONDS; i += 5)); do
    sleep 5
    echo "--- ${i}s, exported: $(ls /sys/class/vduse 2>/dev/null | grep "^$PREFIX" | tr '\n' ' ')"
done

python3 - "$OUT/mconsole" > "$LOG-counters.txt" 2>&1 <<'EOF'
import os, socket, struct, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
s.bind("\0crashtest-%d" % os.getpid())
s.settimeout(5)
cmd = b"proc vduse_guest"
s.sendto(struct.pack("<III512s", 0xcafebabe, 2, len(cmd), cmd), sys.argv[1])
out = b""
while True:
    r = s.recv(4096)
    _, more, n = struct.unpack("<III", r[:12])
    out += r[12:12 + n]
    if not more:
        break
sys.stdout.write(out.decode(errors="replace"))
EOF
echo
if [ "$PHASE" = E ]; then
    sleep 4
    echo "What reached the host's input devices:"
    cat "$LOG-host-events.txt"
fi
echo "Phase $PHASE survived $RUN_SECONDS seconds. Logs: $LOG-*.log"
