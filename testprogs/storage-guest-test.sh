#!/bin/sh
# The init of the storage-test guest, for mkinitramfs.sh -i, which exercises
# the USB storage backend without a USB controller. A mass storage gadget on
# dummy_hcd, set up through configfs, gives the guest a USB disk of 64 MiB,
# which starts zeroed and is writable, and one of 16 MiB, which is read-only
# and starts with the line "InvirtIO read-only disk", or with file systems
# exported, two such disks that each hold an empty FAT file system. The
# backend exports both. The command "replug <n>" on the console takes the
# gadget off the bus and puts it back, and prints a line when it is done.

export PATH=/sbin:/usr/sbin:/bin:/usr/bin
mount -t devtmpfs devtmpfs /dev
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t configfs configfs /sys/kernel/config

RW=/rw.img
RO=/ro.img
dd if=/dev/zero of=$RW bs=1M count=64 2>/dev/null
dd if=/dev/zero of=$RO bs=1M count=16 2>/dev/null
# With file systems exported, both disks hold an empty FAT file system.
if grep -q vduse_storage.fs_prefix /proc/cmdline; then
	mkdosfs -n RWDISK $RW >/dev/null
	mkdosfs -n RODISK $RO >/dev/null
else
	printf 'InvirtIO read-only disk\n' | dd of=$RO conv=notrunc 2>/dev/null
fi

G=/sys/kernel/config/usb_gadget/storage
F=$G/functions/mass_storage.0
mkdir $G
echo 0x1d6b > $G/idVendor
echo 0x0104 > $G/idProduct
mkdir $G/strings/0x409
echo InvirtIO > $G/strings/0x409/manufacturer
echo "InvirtIO test disk" > $G/strings/0x409/product
echo 0123456789 > $G/strings/0x409/serialnumber
mkdir $G/configs/c.1 $F
echo $RW > $F/lun.0/file
mkdir $F/lun.1
echo 1 > $F/lun.1/ro
echo $RO > $F/lun.1/file
ln -s $F $G/configs/c.1/
echo dummy_udc.0 > $G/UDC
echo "storage-guest-test: ready"

while read -r cmd arg; do
	case $cmd in
	replug)
		echo "" > $G/UDC
		sleep 1
		echo dummy_udc.0 > $G/UDC
		echo "storage-guest-test: replugged $arg"
		;;
	esac
done
# Init must not exit once the console's input ends.
while :; do
	sleep 3600
done
