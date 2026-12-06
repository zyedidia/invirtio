This is the Linux host tree for InvirtIO. The host runs this kernel, which
allows more virtio devices and features to be used from VDUSE.

This tree's VDUSE patches allow virtio-gpu and virtio-wlan devices, and fall
back to an unbound workqueue when none of a queue's affinity CPUs is online.
It also adds the `virtio_wlan` host driver. VDUSE also allows ephemeral
virtio-input, virtio-blk and virtio-fs devices, which it removes when the
process that serves them releases the device's file, or with their creator's
control file if they were never opened, and `virtio_input`, `virtio_blk` and
`virtiofs` are hardened against a malicious device. The virtio core marks a
queue of a vDPA device broken when the device reports a used length larger
than the writable part of the buffer. The core is built into the kernel, so
a change to it needs a new kernel.

The kernel is built in `build/` from the Debian kernel's configuration, with
`vdpa`, `vduse`, `virtio_vdpa`, `virtio_wlan`, `virtio_input` and `virtiofs`
as modules and without debug information:

```
cd linux
mkdir -p ../build
cp /boot/config-$(uname -r) ../build/.config
scripts/config --file ../build/.config \
    --set-str SYSTEM_TRUSTED_KEYS "" --set-str SYSTEM_REVOCATION_KEYS "" \
    --disable DEBUG_INFO_DWARF5 --disable DEBUG_INFO_DWARF4 \
    --disable DEBUG_INFO_DWARF_TOOLCHAIN_DEFAULT --enable DEBUG_INFO_NONE \
    --set-str LOCALVERSION "-invirtio" \
    --module VDPA --module VDPA_USER --module VIRTIO_VDPA --module VIRTIO_WLAN \
    --module VIRTIO_INPUT --module VIRTIO_FS
make O=../build olddefconfig
make O=../build -j$(nproc)
sudo make O=../build modules_install
sudo make O=../build install
```

After a change to a module, `make O=../build modules_install` and reloading
the module is enough, without a reboot. A kernel that has `virtiofs` built
in, as the Debian kernel does, needs a new kernel once before the module can
be reloaded.

A new kernel can be tried once beside the installed one. Built with an empty
`LOCALVERSION`, which drops the `+` that a tree away from a release tag
gets, it has a release of its own, so its files in `/boot` and
`/lib/modules` are its own and GRUB lists it after the installed kernel,
which stays the default:

```
mkdir -p ../build-fs
cp ../build/.config ../build-fs/.config
make O=../build-fs LOCALVERSION= olddefconfig
make O=../build-fs LOCALVERSION= -j$(nproc)
sudo make O=../build-fs LOCALVERSION= modules_install install
sudo grub-reboot "Advanced options for Debian GNU/Linux>Debian GNU/Linux, with Linux $(make -s O=../build-fs LOCALVERSION= kernelrelease)"
```

The kernel image is not signed for Secure Boot, so Secure Boot must be off.
