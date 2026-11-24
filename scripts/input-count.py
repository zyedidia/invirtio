#!/usr/bin/env python3
# Count the events that reach the host's input devices for an input guest's
# exported devices, <name>.<n>, by type and without recording which keys are
# pressed, so that a host without a screen can show that input arrives. Run
# as root:
#
#   sudo scripts/input-count.py input-01-00-4 [seconds]
#
# It reads for 60 seconds by default, picks up devices as they appear, and
# prints a line per device at the end.
import glob, os, select, struct, sys, time

if len(sys.argv) not in (2, 3):
    sys.exit("usage: input-count.py <name> [seconds]")
prefix = sys.argv[1]
end = time.time() + (int(sys.argv[2]) if len(sys.argv) == 3 else 60)
fds, counts = {}, []
print(f"Counting input events from {prefix}.<n> until {time.strftime('%H:%M:%S', time.localtime(end))}", flush=True)
while time.time() < end:
    for node in glob.glob(f"/sys/bus/vdpa/devices/{prefix}.*/virtio*/input/input*/event*"):
        dev = "/dev/input/" + os.path.basename(node)
        if any(c[0] == dev for c in fds.values()):
            continue
        try:
            fd = os.open(dev, os.O_RDONLY | os.O_NONBLOCK)
        except OSError:
            continue
        name = open(os.path.join(os.path.dirname(node), "name")).read().strip()
        fds[fd] = [dev, name, 0, 0, 0]
        counts.append(fds[fd])
        print(f"reading {dev}: {name}", flush=True)
    r, _, _ = select.select(list(fds), [], [], 0.5)
    for fd in r:
        try:
            data = os.read(fd, 24 * 64)
        except OSError:
            # A device that was unplugged may come back on the same node.
            os.close(fd)
            del fds[fd]
            continue
        c = fds[fd]
        for off in range(0, len(data) - 23, 24):
            typ, _, value = struct.unpack_from("<HHi", data, off + 16)
            if typ == 1 and value == 1:
                c[2] += 1
            elif typ == 1 and value == 0:
                c[3] += 1
            elif typ == 2:
                c[4] += 1
for dev, name, presses, releases, moves in counts:
    print(f"{dev} {name}: {presses} key presses, {releases} releases, {moves} mouse movements")
if not counts:
    print(f"no device {prefix}.<n> appeared on the host")
