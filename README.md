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
  guest:           mem=2G
  backend options: display
  guest arguments: drm_kms_helper.fbdev_emulation=0
  host driver:     vfio-pci
  guest driver:    amdgpu
  VDUSE device:    created, on the vDPA bus
  host interface:  none
  memory:          133M, peak 162M, limit 2.50G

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
and the compositor see an ordinary input device, while the USB core, `usbhid`
and the HID parsers run in the guest. The guest also exports each USB disk,
such as a USB stick, as a virtio-blk device, so the host sees a `/dev/vd*`
disk while `usb-storage`, `uas`, SCSI and `sd` run in the guest. The host
still parses the disk's partition table and file systems. Other USB devices
on the controller, such as sound cards and webcams, stop working on the host
until the controller is disabled. Like the other guests, its initramfs holds
busybox and the driver guest's init.

```
scripts/invirtio-build-guest.sh -t input
sudo build/invirtio install -guest linux-uml/build-invirtio -input-guest linux-uml/build-input
invirtio list
sudo invirtio enable 01:00.3
invirtio status input-01-00-3
```

The guest creates `input-01-00-3.<n>` for each input device and
`input-01-00-3.disk<n>` for each disk as it appears, the service attaches
it, and VDUSE removes it when the device is unplugged or the guest exits.
`enable` waits until an input device with the vendor and product ID of each
one that the host drove on the controller is back on the host, for up to two
minutes, after which the service still runs if the guest exported any input
device, and refuses a controller that has every keyboard of the host unless
it is given `-force`. Keep another way into the host, such as a second
keyboard or SSH, since a guest that fails keeps the controller's keyboards
until the device is disabled or the host reboots. The host's own USB drivers
have the controller at boot, so its keyboard can type a disk's passphrase.
`enable` refuses a controller with a mounted disk or active swap behind it.

vfio-pci keeps the controller in D0 while its guest runs, instead of putting
it in D3hot while it is idle. The MS-A2's 1022:15b7 controller, which has
its USB-A ports, resets the whole host when a guest starts it after vfio-pci
has reset it, so vfio-pci does not reset that controller. The guest's xHCI
driver resets the controller's state when it starts.

The host treats an exported keyboard like any other, so a compromised guest
can type into the host's session, including SysRq, console switches and the
power, sleep and lid keys that logind acts on, as a malicious USB keyboard
could without InvirtIO. What the guest contains is the USB, HID and storage
code that parses what the devices send. A compromised guest of the 1022:15b7
may also be able to reset the host by putting the controller in D3hot and
back through vfio-pci, and a suspend of the host while the guest runs does
the same transition. It can also slow the host's vDPA management, by
answering the probe of each device it creates as slowly as VDUSE allows,
about 5 seconds, while every VDUSE device's attach and removal waits. A
compromised guest can also serve a disk whose contents attack the host's
file system drivers, read and change what the host writes to an unencrypted
disk, and stall the host's I/O to a disk until the guest exits, including
the partition scan of a new disk, which holds the host's vDPA management
meanwhile. Once the guest exits, the host fails the disk's requests within
the 30 second request timeout, or at once when the disk is removed.

`invirtio-test test-input` tests the input backend without a controller,
with the `input-test` guest, and `invirtio-test test-storage` the storage
backend, with the `storage-test` guest.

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
