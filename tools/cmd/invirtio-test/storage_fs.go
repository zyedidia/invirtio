package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"invirtio/internal/harness"
	"invirtio/internal/vdpa"
)

// hostFS is a file system of the guest that the host has mounted.
type hostFS struct {
	vduse string
	dir   string
}

// fsDevices returns the names of the guest's file systems on the host,
// which are also their tags.
func fsDevices() []string {
	names := harness.Glob("/sys/class/vduse/" + storagePrefix + ".fs*")
	sort.Strings(names)
	return names
}

// virtioDevices returns the host's virtio devices of the guest's file
// systems.
func virtioDevices() []string {
	var devs []string
	for _, name := range fsDevices() {
		devs = append(devs, harness.Glob("/sys/bus/vdpa/devices/"+name+"/virtio*")...)
	}
	return devs
}

// mountAll attaches the guest's file systems as the service does, and
// mounts each, until the writable and the read-only one are mounted.
func (s *storageSuite) mountAll(timeout time.Duration) bool {
	s.unmountAll()
	mounted := map[string]bool{}
	ok := harness.Wait(func() bool {
		for _, name := range fsDevices() {
			if mounted[name] {
				continue
			}
			if !vdpa.Attached(name) && harness.Attach(name) != nil {
				// A device whose queues are not set up yet refuses.
				continue
			}
			if len(harness.Glob("/sys/bus/vdpa/devices/"+name+"/virtio*/driver")) == 0 {
				continue
			}
			dir := filepath.Join(s.out, "mnt", name)
			if os.MkdirAll(dir, 0755) != nil || unix.Mount(name, dir, "virtiofs", unix.MS_NOSUID|unix.MS_NODEV, "") != nil {
				continue
			}
			mounted[name] = true
			f := &hostFS{vduse: name, dir: dir}
			probe := filepath.Join(dir, "probe")
			if err := os.WriteFile(probe, nil, 0644); errors.Is(err, unix.EROFS) {
				s.roFS = f
			} else {
				os.Remove(probe)
				s.rwFS = f
			}
		}
		return s.rwFS != nil && s.roFS != nil
	}, timeout, 100*time.Millisecond)
	return s.Check(ok, "the writable and the read-only file system appear on the host and are mounted (%v)", fsDevices())
}

// unmountAll unmounts the guest's file systems, also after the guest died.
func (s *storageSuite) unmountAll() bool {
	ok := true
	for _, f := range []*hostFS{s.rwFS, s.roFS} {
		if f != nil && unix.Unmount(f.dir, unix.MNT_DETACH) != nil {
			ok = false
		}
	}
	s.rwFS, s.roFS = nil, nil
	return ok
}

func fileHash(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func (s *storageSuite) testFSData() {
	if s.rwFS == nil {
		return
	}
	dir := s.rwFS.dir
	data := make([]byte, dataBytes)
	rand.Read(data)
	s.data = sha256.Sum256(data)
	f, err := os.Create(filepath.Join(dir, "data.bin"))
	if !s.Check(err == nil, "data: a file is created%s", errSuffix(err)) {
		return
	}
	_, err = f.Write(data)
	s.Check(err == nil, "data: %d MiB are written%s", dataBytes>>20, errSuffix(err))
	err = f.Sync()
	s.Check(err == nil, "data: the file is synced%s", errSuffix(err))
	f.Close()

	sub := filepath.Join(dir, "dir")
	err = os.Mkdir(sub, 0755)
	if s.Check(err == nil, "data: a directory is made%s", errSuffix(err)) {
		err = os.WriteFile(filepath.Join(sub, "a"), []byte("InvirtIO\n"), 0644)
		s.Check(err == nil, "data: a file in it is written%s", errSuffix(err))
		err = os.Rename(filepath.Join(sub, "a"), filepath.Join(sub, "b"))
		s.Check(err == nil, "data: the file is renamed%s", errSuffix(err))
		entries, err := os.ReadDir(sub)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		s.Check(err == nil && slices.Equal(names, []string{"b"}), "data: the directory lists only the renamed file (%v)%s", names, errSuffix(err))
		got, err := os.ReadFile(filepath.Join(sub, "b"))
		s.Check(err == nil && bytes.Equal(got, []byte("InvirtIO\n")), "data: the renamed file reads back%s", errSuffix(err))
		err = os.Remove(filepath.Join(sub, "b"))
		s.Check(err == nil, "data: the file is removed%s", errSuffix(err))
		err = os.Remove(sub)
		s.Check(err == nil, "data: the directory is removed%s", errSuffix(err))
	}
	var st unix.Statfs_t
	err = unix.Statfs(dir, &st)
	s.Check(err == nil && st.Blocks > 0, "data: statfs reports the file system's size%s", errSuffix(err))

	// A new mount reads what the guest has, not what the host cached.
	if !s.mountAll(20 * time.Second) {
		return
	}
	sum, err := fileHash(filepath.Join(s.rwFS.dir, "data.bin"))
	s.Check(err == nil && sum == s.data, "data: the file reads back the same after a new mount%s", errSuffix(err))
}

func (s *storageSuite) testFSReadOnly() {
	if s.roFS == nil {
		return
	}
	_, err := os.ReadDir(s.roFS.dir)
	s.Check(err == nil, "readonly: the file system lists%s", errSuffix(err))
	err = os.WriteFile(filepath.Join(s.roFS.dir, "file"), []byte("x"), 0644)
	s.Check(errors.Is(err, unix.EROFS), "readonly: a write fails with EROFS (%v)", err)
}

// The contents of the file that the first replug writes without a sync,
// which the unmount must write to the disk.
var unsynced = []byte("InvirtIO unsynced\n")

func (s *storageSuite) testFSHotplug() {
	for i := 0; i < s.cycles; i++ {
		before := virtioDevices()
		if i == 0 && s.rwFS != nil {
			err := os.WriteFile(filepath.Join(s.rwFS.dir, "unsynced.txt"), unsynced, 0644)
			s.Check(err == nil, "hotplug: a file is written without a sync%s", errSuffix(err))
		}
		if !s.Check(s.unmountAll(), "hotplug %d: the file systems are unmounted", i) {
			return
		}
		done := fmt.Sprintf("storage-guest-test: replugged %d", i)
		if !s.Check(s.guest.Send(fmt.Sprintf("replug %d", i)) == nil, "hotplug %d: the replug is sent", i) {
			return
		}
		if !s.Check(s.guest.WaitFor(done, 20*time.Second), "hotplug %d: the guest replugs its disks", i) {
			return
		}
		gone := harness.Wait(func() bool {
			for _, d := range before {
				if harness.Exists("/sys/bus/virtio/devices/" + d) {
					return false
				}
			}
			return true
		}, 10*time.Second, 50*time.Millisecond)
		if !s.Check(gone, "hotplug %d: the replugged file systems disappear from the host", i) {
			return
		}
		if !s.mountAll(20 * time.Second) {
			return
		}
		sum, err := fileHash(filepath.Join(s.rwFS.dir, "data.bin"))
		if !s.Check(err == nil && sum == s.data, "hotplug %d: the file keeps its data%s", i, errSuffix(err)) {
			return
		}
		if i == 0 {
			got, err := os.ReadFile(filepath.Join(s.rwFS.dir, "unsynced.txt"))
			s.Check(err == nil && bytes.Equal(got, unsynced),
				"hotplug: the file written without a sync reached the disk at the unmount%s", errSuffix(err))
		}
	}
	s.Check(len(fsDevices()) == 2,
		"hotplug: after %d cycles only the live file systems exist (%v)", s.cycles, fsDevices())
}

// testFSDeath stops the guest, so that a lookup waits in it, and kills it.
// The host fails the lookup once the device is gone, every file system
// goes, and the mounts can be unmounted.
func (s *storageSuite) testFSDeath() {
	pid := harness.UMLPid(s.guest.Pid())
	if !s.Check(pid > 0, "death: the guest's UML process is found") || s.rwFS == nil {
		s.guest.Kill()
		return
	}
	syscall.Kill(pid, syscall.SIGSTOP)
	result := make(chan error, 1)
	missing := filepath.Join(s.rwFS.dir, fmt.Sprintf("missing-%d", time.Now().UnixNano()))
	go func() {
		_, err := os.Stat(missing)
		result <- err
	}()
	select {
	case err := <-result:
		s.Check(false, "death: a lookup waits while the guest is stopped (it ended: %v)", err)
	case <-time.After(2 * time.Second):
	}
	syscall.Kill(pid, syscall.SIGKILL)
	select {
	case err := <-result:
		s.Check(err != nil && !errors.Is(err, os.ErrNotExist),
			"death: the lookup that the guest held fails (%v)", err)
	case <-time.After(30 * time.Second):
		s.Check(false, "death: the lookup that the guest held ends within 30 seconds")
	}
	gone := harness.Wait(func() bool { return len(fsDevices()) == 0 }, 30*time.Second, 100*time.Millisecond)
	s.Check(gone, "death: every file system disappears from the host after the guest is killed (%v)", fsDevices())
	s.Check(s.unmountAll(), "death: the mounts can be unmounted")
	s.guest.Wait(30 * time.Second)
	s.guest.Kill()
}
