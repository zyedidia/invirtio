# InvirtIO

InvirtIO is a system for creating virtio devices that are backed by real Linux
device drivers running in userspace and controlling the device. This is done
by using VFIO to give device control to a userspace process that is running
User-Mode Linux with the actual Linux device driver. The UML instance then
exports a VirtIO device to the host using VDUSE.

![InvirtIO Architecture](assets/invirtio.png)

* linux-uml holds the source code for the UML guest. There are significant
  modifications here.
* linux-host holds the source code for the host kernel. Most modifications here
  are contained to kernel modules so they can be reloaded without rebooting the
  host kernel (after installing a custom kernel in the host).

Run `./download.sh --shallow` to download the two Linux kernels and the GPU
firmware.

## Requirements

The host runs the kernel from `linux-host`, built and installed as
described in `linux-host/README.md`.

A guest asks the host for huge pages of its memory, which let the IOMMU
and a GPU's page tables map it in large pages. The host grants them when
its policy for shared memory is `advise`, which
`transparent_hugepage_shmem=advise` on its kernel command line sets.
Without them, a GPU guest serves workloads that stream through large
buffers, such as LLM inference, at a fraction of native speed.

## Building

```
./download.sh --shallow
make -C launcher
make -C tools
scripts/invirtio-build-guest.sh
```

The last step builds one UML guest with every supported driver, in
`linux-uml/build-invirtio`, and its initramfs. With `-H`, it builds the
guest with Clang and hardening against bugs in the drivers instead: shadow
stacks, kCFI, and memory protection keys that keep the VirtIO transport's
state out of the drivers' reach (`docs/MPK.md`). That guest goes to
`linux-uml/build-invirtio-hardened`.

## Installing

```
sudo build/invirtio install -guest linux-uml/build-invirtio
```

This installs the guest, the launcher and `invirtio` itself. Add `-n` to
see the commands it would run without running them.

## Using a device

`invirtio list` shows the host's WiFi, Ethernet, display and USB xHCI
devices, their current drivers, and whether the guest can drive them. To
move a WiFi or Ethernet device into a guest:

```
sudo invirtio enable 06:00.0
```

The device stays in its guest until it is disabled or the host reboots,
and every boot starts with each device on its host driver. The host then
sees a `virtio_wlan` or `virtio_net` interface in place of
the device, which NetworkManager can use as usual.

```
invirtio status
sudo invirtio console wlan-06-00-0
sudo invirtio disable wlan-06-00-0
```

`status` shows each device's guest and host interface, `console` attaches
to the guest's shell (Ctrl-] detaches), and `disable` returns the device to
its host driver. `sudo invirtio uninstall` disables every device and
removes InvirtIO.

On a machine with its WiFi card, one port of an Intel X710, and the GPU in
guests, `invirtio status` shows:

```
gpu-01-00-0 (gpu, 0000:01:00.0)
  service:         active
  guest:           mem=4G
  backend options: display
  guest arguments: drm_kms_helper.fbdev_emulation=0
  host driver:     vfio-pci
  guest driver:    amdgpu
  VDUSE device:    created, on the vDPA bus
  host interface:  none
  memory:          133M, peak 162M, limit 4.50G

net-05-00-0 (net, 0000:05:00.0)
  service:         active
  guest:           mem=256M
  host driver:     vfio-pci
  guest driver:    i40e
  VDUSE device:    created, on the vDPA bus
  host interface:  eth0 (down)
  memory:          21M, peak 26M, limit 768M

wlan-06-00-0 (wlan, 0000:06:00.0)
  service:         active
  guest:           mem=256M
  host driver:     vfio-pci
  guest driver:    mt7921e
  VDUSE device:    created, on the vDPA bus
  host interface:  wlan0 (up)
  memory:          24M, peak 26M, limit 768M
```

The host's `vfio-pci` holds each device for its guest, the guest runs the
device's own driver, and the host uses the interface that the VDUSE device
gives it.

## USB keyboards, mice and disks

An input guest drives a whole xHCI controller and exports each USB input
device behind it, such as a keyboard or a mouse, as a virtio-input device of
its own. The host's unmodified `virtio_input` drives it, so evdev, libinput
and the compositor see an ordinary input device, while the USB core,
`usbhid` and the HID parsers run in the guest. The guest also exports the
USB disks behind it, such as USB sticks, with `usb-storage`, `uas`, SCSI and
`sd` running in the guest, in one of two ways that `enable -storage`
chooses. With `fs`, the default, the guest mounts the file system on each
partition, or on a disk without partitions, and exports it as a virtio-fs
device, so the host's FUSE client gets files while the guest's ext4, vfat,
exFAT or NTFS driver parses the disk. With `blk`, the guest exports each
disk as a virtio-blk device, so the host sees a `/dev/vd*` disk and parses
its partition table and file systems itself, and can unlock LUKS, image or
partition it. Other USB devices on the controller, such as sound cards and
webcams, stop working on the host until the controller is disabled. Like the
other guests, its initramfs holds busybox and the driver guest's init.

```
scripts/invirtio-build-guest.sh -t input
sudo build/invirtio install -guest linux-uml/build-invirtio -input-guest linux-uml/build-input
invirtio list
sudo invirtio enable 01:00.3
invirtio status input-01-00-3
```

The guest creates `input-01-00-3.<n>` for each input device, and
`input-01-00-3.fs<n>` for each file system or `input-01-00-3.disk<n>` for
each disk, as it appears, the service attaches it, and VDUSE removes it when
the device is unplugged or the guest exits. A file system is mounted on the
host by hand, with its name as its tag and the `nosuid` and `nodev` options,
as `mount -t virtiofs -o nosuid,nodev input-01-00-3.fs0 /mnt` does, and
`invirtio status` lists the tags and the virtiofs mounts of each. A mount
stays after its device is removed, failing every access, until it is
unmounted, and a later file system can get the same tag. The guest mounts
vfat, exFAT and NTFS file systems with their owner as root, so the host's
permission checks let only root write to them. The guest keeps each file
system mounted while its disk is plugged in, so a FAT or exFAT file system
stays marked as not cleanly unmounted, which Windows and fsck.fat report,
although the host's unmount writes all of its data. A card that is swapped
in a reader within a second, faster than the guest looks, can take writes
meant for the card before it, as with a mounted card on any Linux host.
`enable` waits until an input device with the vendor and product ID of each
one that the host drove on the controller is back on the host, for up to two
minutes, after which the service still runs if the guest exported any input
device, and refuses a controller that has every keyboard of the host unless
it is given `-force`. Keep another way into the host, such as a second
keyboard or SSH, since a guest that fails keeps the controller's keyboards
until the device is disabled or the host reboots. The host's own USB drivers
have the controller at boot, so its keyboard can type a disk's passphrase.
`enable` refuses a controller with a mounted disk or active swap behind it,
and `disable` warns about the mounts of the guest's disks and file systems,
which lose what is not written yet.

vfio-pci keeps the controller in D0 while its guest runs, instead of putting
it in D3hot while it is idle. The MS-A2's 1022:15b7 controller, which has
its USB-A ports, resets the whole host when a guest starts it after vfio-pci
has reset it, so vfio-pci does not reset that controller. The guest's xHCI
driver resets the controller's state when it starts.

The host treats an exported keyboard like any other, so a compromised guest
can type into the host's session, including SysRq, console switches and the
power, sleep and lid keys that logind acts on, as a malicious USB keyboard
could without InvirtIO. What the guest contains is the USB, HID and storage
code that parses what the devices send, and with `-storage fs` the file
system drivers too. A compromised guest of the 1022:15b7 may also be able to
reset the host by putting the controller in D3hot and back through vfio-pci,
and a suspend of the host while the guest runs does the same transition. It
can also slow the host's vDPA management, by answering the probe of each
device it creates as slowly as VDUSE allows, about 5 seconds, while every
VDUSE device's attach and removal waits. A compromised guest can also read
and change everything on the disks and file systems that it exports, and
stall the host's I/O to them until it exits. With `-storage blk`, it can
serve a disk whose contents attack the host's file system drivers, and a
stall of the partition scan of a new disk holds the host's vDPA management
meanwhile. With `-storage fs`, the guest sees the plaintext of what the host
writes, and it chooses each file's mode and device number, which the host
honors for every user, since virtiofs mounts allow other users, unless the
mount has `nosuid` and `nodev`. The guest hides the setuid and setgid bits
and device numbers that a disk holds from the host, which can only clear
those bits, as a write, a truncate or a change of owner does, but a
compromised guest need not hide them. Once the guest exits, the host fails
the outstanding requests within the 30 second request timeout of a disk, or
within a second for a file system, or at once when the device is removed.
The host's `virtiofs` must be the one from `linux-host`, which checks the
guest's replies and fails the requests of a dead guest. A kernel built from
the Debian configuration has `virtiofs` built in, so it takes a new
`linux-host` kernel, built as `linux-host/README.md` describes, before the
module can be reloaded.

`invirtio-test test-input` tests the input backend without a controller,
with the `input-test` guest, and `invirtio-test test-storage` the storage
backend, with the `storage-test` guest, which `-mode fs` runs with file
systems.

## GPUs

InvirtIO also supports controlling AMD GPU devices from userspace. A GPU's
guest runs `amdgpu` and exports the GPU to the host as a virtio-gpu device with
DRM native context, so host applications render on the real GPU through Mesa's
`amdgpu` virtio backend, and the guest shows the host's display manager on the
GPU's own connectors. It has been tested with the Radeon 610M iGPU of an MS-A2
(AMD Ryzen APU).

The GPU guest is separate from the WiFi and Ethernet guest. The host
applications need a Mesa built with the `amdgpu` virtio backend and a
patched libdrm, which goes to `/opt/invirtio/mesa` next to the system's
Mesa:

```
scripts/mesa-build.sh /opt/invirtio/mesa
scripts/invirtio-build-guest.sh -t invirtio-gpu
sudo build/invirtio install -guest linux-uml/build-invirtio -gpu-guest linux-uml/build-invirtio-gpu
```

`mesa-build.sh` needs Mesa's build dependencies (`apt build-dep mesa`), and
asks for sudo to copy the build into `/opt`.

To switch the display manager to the GPU's guest, run from a text console
or a remote login, since the switch ends the graphical sessions:

```
sudo invirtio enable -rom vbios.rom 0000:01:00.0
```

An APU keeps its VBIOS in the host's ACPI tables, which the guest cannot
read, so `-rom` gives the guest an image of it that was dumped on the
host. The switch stops the display manager, moves the GPU to `vfio-pci`,
starts the guest as `invirtio@gpu-01-00-0`, and once the guest's DRM card
is on the host, starts the display manager again. Graphical sessions take
`/opt/invirtio/mesa` meanwhile. If the display manager does not start, the
GPU goes back to its host driver. The switch logs to
`journalctl -u invirtio-display-gpu-01-00-0`.

As with other devices, the switch lasts until the GPU is disabled or the
host reboots. To switch back without a reboot, again from a text console or
a remote login:

```
sudo invirtio disable gpu-01-00-0
```

# AI Assistance

The code in this project has been written and reviewed with AI assistance.
