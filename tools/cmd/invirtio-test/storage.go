package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"invirtio/internal/harness"
	"invirtio/internal/mconsole"
	"invirtio/internal/vdpa"
)

func init() {
	register("test-storage", "test the VDUSE backend for USB disks", cmdTestStorage)
}

const storagePrefix = "vst-test"

// The disks that storage-guest-test.sh gives the guest, in 512-byte
// sectors, and the first line of the read-only one.
const (
	rwSectors = 64 * 2048
	roSectors = 16 * 2048
	roLine    = "InvirtIO read-only disk\n"
	// The test writes this much to the writable disk and checks it after
	// every replug.
	dataBytes = 32 << 20
)

// hostDisk is a host disk that virtio_blk made for one of the guest's disks.
type hostDisk struct {
	vduse string
	block string
}

func (d hostDisk) node() string { return "/dev/" + d.block }

type storageSuite struct {
	harness.Checker
	out      string
	guestDir string
	mc       string
	cycles   int
	// The kind is the launcher's export: storage for disks or fs for file
	// systems.
	kind   string
	guest  *harness.Guest
	rwFS   *hostFS
	roFS   *hostFS
	rw, ro *hostDisk
	data   [sha256.Size]byte
}

func cmdTestStorage(args []string) error {
	root := harness.RepoRoot()
	fs := newFlags("test-storage", `
usage: invirtio-test test-storage [options]

Test the VDUSE backend for USB disks without a USB controller. The guest runs
under the launcher with -e storage,`+storagePrefix+`, and its init,
storage-guest-test.sh, gives it a writable USB disk of 64 MiB and a read-only
one of 16 MiB through a mass storage gadget on dummy_hcd, which the backend
exports as ephemeral virtio-blk devices. The test attaches each and checks,
through the host's disks:

  identity  the sizes, the read-only flag and the serials match the guest's
  data      what the host writes to the writable disk and flushes reads back
  readonly  the read-only disk reads the guest's data and refuses writes
  hotplug   disks that the guest replugs disappear from the host and come
            back with their data, -cycles times
  death     after the guest stops and is killed, the host fails a read that
            the guest holds, and every disk disappears from the host

With -mode fs, the guest runs with -e fs,`+storagePrefix+` instead, both disks
hold a FAT file system, and the backend exports each file system as an
ephemeral virtio-fs device. The test mounts each with mount -t virtiofs -o
nosuid,nodev and checks:

  data      a file that the host writes and syncs reads back after a new
            mount, and directories, renames and removals work
  readonly  the read-only file system lists and refuses to be written
  hotplug   file systems that the guest replugs disappear from the host and
            come back with their files, -cycles times
  death     after the guest stops and is killed, the host fails a lookup
            that the guest holds, every file system disappears from the
            host, and the mounts can be unmounted

Build the guest with scripts/invirtio-build-guest.sh -t storage-test. Run as
root on the linux-host kernel, with a vduse module that allows ephemeral
virtio-blk and virtio-fs devices, and for -mode fs the linux-host virtiofs.`)
	guest := fs.String("guest", filepath.Join(root, "linux-uml/build-storage-test"), "the build directory of the guest")
	out := fs.String("out", filepath.Join(root, "build/test-storage"), "the output directory")
	cycles := fs.Int("cycles", 10, "the number of hotplug cycles")
	mode := fs.String("mode", "blk", "blk to export the disks, or fs to export their file systems")
	fs.Parse(args)
	if *mode != "blk" && *mode != "fs" {
		fs.Usage()
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		os.Exit(2)
	}
	requireRoot()

	harness.KillGuestsOnSignal()
	s := &storageSuite{guestDir: *guest, cycles: *cycles, kind: "storage"}
	if *mode == "fs" {
		s.kind = "fs"
	}
	var err error
	if s.out, err = filepath.Abs(*out); err != nil {
		return err
	}
	if err := os.MkdirAll(s.out, 0755); err != nil {
		return err
	}
	driver := "virtio_blk"
	if s.kind == "fs" {
		driver = "virtiofs"
	}
	if err := harness.Modprobe("vduse", "virtio_vdpa", driver); err != nil {
		return err
	}
	mark := harness.KernelMark()

	if s.kind == "fs" {
		// The built-in virtiofs of a Debian kernel waits forever for a
		// dead guest, which the death test makes.
		out := harness.Run("modprobe", "--show-depends", "virtiofs").Output()
		if !strings.Contains(out, "virtiofs.ko") {
			return errors.New("the host's virtiofs is built in, not the linux-host module that -mode fs needs")
		}
		defer s.unmountAll()
		if !s.start() {
			return s.Report()
		}
		s.testFSData()
		s.testFSReadOnly()
		s.testFSHotplug()
		s.checkCounters()
		s.testFSDeath()
	} else {
		if !s.start() {
			return s.Report()
		}
		s.testIdentity()
		s.testData()
		s.testReadOnly()
		s.testHotplug()
		s.checkCounters()
		s.testDeath()
	}

	warns := harness.Warnings(harness.KernelLogSince(mark))
	s.Check(len(warns) == 0, "the host logs no warnings: %s", strings.Join(warns, "; "))
	return s.Report()
}

func (s *storageSuite) start() bool {
	s.mc = filepath.Join(s.out, "mconsole")
	os.Remove(s.mc)
	argv := []string{
		filepath.Join(harness.RepoRoot(), "build/invirtio-launch"),
		"-u", "nobody", "-t", "20", "-s", s.mc,
		"-i", filepath.Join(s.guestDir, "initramfs/initramfs.cpio"),
		"-e", s.kind + "," + storagePrefix,
		filepath.Join(s.guestDir, "linux"), "mem=256M",
	}
	g, err := harness.StartGuest(filepath.Join(s.out, "guest.log"), argv...)
	if !s.Check(err == nil, "the guest starts%s", errSuffix(err)) {
		return false
	}
	s.guest = g
	if !s.Check(g.WaitFor("storage-guest-test: ready", 60*time.Second), "the guest's test script starts") {
		g.Kill()
		return false
	}
	if s.kind == "fs" {
		return s.mountAll(20 * time.Second)
	}
	return s.attachAll(20 * time.Second)
}

// storageDevices returns the names of the guest's disks on the host.
func storageDevices() []string {
	names := harness.Glob("/sys/class/vduse/" + storagePrefix + ".disk*")
	sort.Strings(names)
	return names
}

// attachAll attaches the guest's disks as the service does, and finds the
// host disk of each, until the writable and the read-only one are there.
func (s *storageSuite) attachAll(timeout time.Duration) bool {
	s.rw, s.ro = nil, nil
	ok := harness.Wait(func() bool {
		for _, name := range storageDevices() {
			if !vdpa.Attached(name) && harness.Attach(name) != nil {
				// A device whose queues are not set up yet refuses.
				continue
			}
			blocks := harness.Glob("/sys/bus/vdpa/devices/" + name + "/virtio*/block/*")
			if len(blocks) == 0 {
				continue
			}
			// Glob gives base names.
			d := &hostDisk{vduse: name, block: blocks[0]}
			if blockAttr(d, "ro") == "1" {
				s.ro = d
			} else {
				s.rw = d
			}
		}
		return s.rw != nil && s.ro != nil
	}, timeout, 100*time.Millisecond)
	return s.Check(ok, "the writable and the read-only disk appear on the host and are attached (%v)", storageDevices())
}

func blockAttr(d *hostDisk, attr string) string {
	return harness.Read(filepath.Join("/sys/block", d.block, attr))
}

func (s *storageSuite) testIdentity() {
	for _, c := range []struct {
		d       *hostDisk
		sectors int
		ro      string
	}{{s.rw, rwSectors, "0"}, {s.ro, roSectors, "1"}} {
		if c.d == nil {
			continue
		}
		s.Check(blockAttr(c.d, "size") == fmt.Sprint(c.sectors),
			"identity: %s has %d sectors (%s)", c.d.vduse, c.sectors, blockAttr(c.d, "size"))
		s.Check(blockAttr(c.d, "ro") == c.ro, "identity: %s has ro=%s", c.d.vduse, c.ro)
		serial := c.d.vduse
		if len(serial) > 20 {
			serial = serial[:20]
		}
		s.Check(blockAttr(c.d, "serial") == serial,
			"identity: %s has the serial %q (%q)", c.d.vduse, serial, blockAttr(c.d, "serial"))
	}
}

// alignedBuf returns a page-aligned buffer, which O_DIRECT needs.
func alignedBuf(n int) []byte {
	b, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	return b
}

// readHash reads n bytes from the start of a disk with O_DIRECT and returns
// their hash.
func readHash(d *hostDisk, n int) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	fd, err := unix.Open(d.node(), unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if err != nil {
		return sum, err
	}
	defer unix.Close(fd)
	buf := alignedBuf(1 << 20)
	defer unix.Munmap(buf)
	h := sha256.New()
	for off := 0; off < n; off += len(buf) {
		if _, err := unix.Pread(fd, buf, int64(off)); err != nil {
			return sum, err
		}
		h.Write(buf)
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func (s *storageSuite) testData() {
	if s.rw == nil {
		return
	}
	fd, err := unix.Open(s.rw.node(), unix.O_RDWR|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if !s.Check(err == nil, "data: %s opens for writing%s", s.rw.node(), errSuffix(err)) {
		return
	}
	defer unix.Close(fd)
	buf := alignedBuf(1 << 20)
	defer unix.Munmap(buf)
	h := sha256.New()
	for off := 0; off < dataBytes; off += len(buf) {
		rand.Read(buf)
		h.Write(buf)
		if _, err := unix.Pwrite(fd, buf, int64(off)); !s.Check(err == nil, "data: the write at %d works%s", off, errSuffix(err)) {
			return
		}
	}
	copy(s.data[:], h.Sum(nil))
	s.Check(unix.Fsync(fd) == nil, "data: the flush works")
	sum, err := readHash(s.rw, dataBytes)
	s.Check(err == nil && sum == s.data, "data: the %d MiB written read back the same%s", dataBytes>>20, errSuffix(err))
}

func (s *storageSuite) testReadOnly() {
	if s.ro == nil {
		return
	}
	fd, err := unix.Open(s.ro.node(), unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if !s.Check(err == nil, "readonly: %s opens%s", s.ro.node(), errSuffix(err)) {
		return
	}
	buf := alignedBuf(4096)
	defer unix.Munmap(buf)
	_, err = unix.Pread(fd, buf, 0)
	unix.Close(fd)
	s.Check(err == nil && bytes.HasPrefix(buf, []byte(roLine)), "readonly: the disk starts with %q%s", roLine, errSuffix(err))

	// The block layer refuses either the open for writing or the write.
	fd, err = unix.Open(s.ro.node(), unix.O_RDWR|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if err == nil {
		_, err = unix.Pwrite(fd, buf, 0)
		unix.Close(fd)
	}
	s.Check(err != nil, "readonly: a write to the disk fails (%v)", err)
}

func (s *storageSuite) testHotplug() {
	for i := 0; i < s.cycles; i++ {
		before := s.rw
		if !s.Check(before != nil, "hotplug %d: the writable disk is present", i) {
			return
		}
		done := fmt.Sprintf("storage-guest-test: replugged %d", i)
		if !s.Check(s.guest.Send(fmt.Sprintf("replug %d", i)) == nil, "hotplug %d: the replug is sent", i) {
			return
		}
		if !s.Check(s.guest.WaitFor(done, 20*time.Second), "hotplug %d: the guest replugs its disks", i) {
			return
		}
		// The old host disk goes before the new one is attached.
		gone := harness.Wait(func() bool {
			return !harness.Exists(filepath.Join("/sys/block", before.block, "device")) ||
				!harness.Exists("/sys/class/vduse/"+before.vduse)
		}, 10*time.Second, 50*time.Millisecond)
		if !s.Check(gone, "hotplug %d: the replugged disks disappear from the host", i) {
			return
		}
		if !s.attachAll(20 * time.Second) {
			return
		}
		sum, err := readHash(s.rw, dataBytes)
		if !s.Check(err == nil && sum == s.data, "hotplug %d: the writable disk keeps its data%s", i, errSuffix(err)) {
			return
		}
	}
	s.Check(len(storageDevices()) == 2,
		"hotplug: after %d cycles only the live disks exist (%v)", s.cycles, storageDevices())
}

// checkCounters reads the guest's VDUSE counters through the mconsole.
func (s *storageSuite) checkCounters() {
	text, err := mconsole.Request(s.mc, "proc vduse_guest")
	if !s.Check(err == nil, "the guest's counters can be read%s", errSuffix(err)) {
		return
	}
	os.WriteFile(filepath.Join(s.out, "vduse_guest.txt"), []byte(text), 0644)
	for _, name := range []string{"start_errors", "inject_errors", "iova_map_errors"} {
		total := int64(0)
		for _, line := range strings.Split(text, "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[0] == name {
				var v int64
				fmt.Sscan(f[1], &v)
				total += v
			}
		}
		s.Check(total == 0, "the guest's %s counters are zero (%d)", name, total)
	}
}

// testDeath stops the guest, so that a read waits in it, and kills it. The
// host fails the read once VDUSE removes the disk, and every disk goes.
func (s *storageSuite) testDeath() {
	pid := harness.UMLPid(s.guest.Pid())
	if !s.Check(pid > 0, "death: the guest's UML process is found") || s.rw == nil {
		s.guest.Kill()
		return
	}
	syscall.Kill(pid, syscall.SIGSTOP)
	result := make(chan error, 1)
	go func() {
		fd, err := unix.Open(s.rw.node(), unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
		if err != nil {
			result <- err
			return
		}
		defer unix.Close(fd)
		buf := alignedBuf(4096)
		defer unix.Munmap(buf)
		_, err = unix.Pread(fd, buf, 4096)
		result <- err
	}()
	select {
	case err := <-result:
		s.Check(false, "death: a read waits while the guest is stopped (it ended: %v)", err)
	case <-time.After(2 * time.Second):
	}
	syscall.Kill(pid, syscall.SIGKILL)
	select {
	case err := <-result:
		s.Check(err != nil, "death: the read that the guest held fails (%v)", err)
	case <-time.After(30 * time.Second):
		s.Check(false, "death: the read that the guest held ends within 30 seconds")
	}
	gone := harness.Wait(func() bool { return len(storageDevices()) == 0 }, 30*time.Second, 100*time.Millisecond)
	s.Check(gone, "death: every disk disappears from the host after the guest is killed (%v)", storageDevices())
	s.guest.Wait(30 * time.Second)
	s.guest.Kill()
}
