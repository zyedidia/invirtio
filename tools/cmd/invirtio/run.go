package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"invirtio/internal/command"
	"invirtio/internal/pci"
	"invirtio/internal/record"
	"invirtio/internal/sysfs"
	"invirtio/internal/vdpa"
)

// How long the guest has to create its device before the supervisor gives up
// on attaching it.
const attachTimeout = 120 * time.Second

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: invirtio run <name>\n\nRun the guest of an enabled device in the foreground and attach its device\nto the host. The transient service invirtio@<name> that enable starts runs\nthis.")
	}
	fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(2)
	}
	requireRoot()
	name := fs.Arg(0)
	dev, err := record.Load(name)
	if err != nil {
		return err
	}
	kernel, _, _ := guestFiles(dev.Type)
	if _, err := os.Stat(kernel); err != nil {
		return guestMissing(dev.Type)
	}
	if noResetDevices[pci.IDs(dev.Address)] {
		dev.NoReset = true
	}
	return supervise(name, dev)
}

// modules returns the host modules that a device needs.
func modules(dev *record.Device) []string {
	mods := []string{"vfio-pci", "vduse", "vdpa", "virtio_vdpa"}
	switch dev.Type {
	case "wlan":
		mods = append(mods, "virtio_wlan")
	case "gpu":
		mods = append(mods, "virtio_gpu")
	case "input":
		mods = append(mods, "virtio_input")
		if dev.StorageMode() == "fs" {
			mods = append(mods, "virtiofs")
		} else {
			mods = append(mods, "virtio_blk")
		}
	}
	return mods
}

func guestArgs(name string, dev *record.Device, cgroup string) []string {
	kernel, initrd, _ := guestFiles(dev.Type)
	device := dev.Address
	if dev.ROM != "" {
		device += ",rom=" + dev.ROM
	}
	if dev.WCBars != "" {
		device += ",wc_bars=" + dev.WCBars
	}
	// vfio-pci keeps a USB controller in D0 rather than in D3hot while no
	// guest has it open, and does not reset a NoReset device.
	if dev.Type == "input" {
		device += ",d0"
	}
	if dev.NoReset {
		device += ",noreset"
	}
	args := []string{
		"-u", guestUser, "-b", "-d", device, "-i", initrd,
		"-s", record.MconsolePath(name), "-t", "30",
	}
	// The guest of a USB controller creates an ephemeral virtio-input
	// device, <name>.<n>, for each input device behind the controller, and
	// an ephemeral virtio-fs device, <name>.fs<n>, for each file system on
	// its disks, or a virtio-blk device, <name>.disk<n>, for each disk, with
	// no in-flight log, and the launcher gives it the prefixes.
	if dev.Type == "input" && dev.StorageMode() == "blk" {
		args = append(args, "-e", "input,"+name, "-e", "storage,"+name)
	} else if dev.Type == "input" {
		args = append(args, "-e", "input,"+name, "-e", "fs,"+name)
	} else {
		args = append(args, "-e", fmt.Sprintf("%s,%s,log=%s", dev.Type, name, logPath(name)))
	}
	// A guest with vfio_uml.eager_dma=1 pins all of its RAM, and a GPU's
	// guest pins the BOs that the GPU reaches in system memory.
	args = append(args, "-l", strconv.FormatInt(dev.MemlockMiB(), 10))
	if cgroup != "" {
		args = append(args, "-g", cgroup)
	}
	if dev.IRQCPUs != "" {
		args = append(args, "-a", dev.IRQCPUs)
	}
	args = append(args, kernel, "mem="+dev.GuestMemory())
	if dev.Type != "input" {
		backend := "vduse_guest.device=" + dev.Type + "," + name
		for _, opt := range dev.Options {
			backend += "," + opt
		}
		args = append(args, backend)
	}
	return append(args, dev.Args...)
}

func supervise(name string, dev *record.Device) error {
	// The launcher's parent-death signal follows the thread that started
	// it, so that thread stays with this goroutine.
	runtime.LockOSThread()
	journalStdout = onJournal(1)
	journalStderr = onJournal(2)

	// A stop signal that arrives while the guest starts is handled once the
	// launcher runs, or ends the run before it starts.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)

	if err := command.Run("modprobe", append([]string{"-a"}, modules(dev)...)...); err != nil {
		return err
	}
	if err := record.MakeDirs(); err != nil {
		return err
	}
	lock, err := lockDevice(name)
	if err != nil {
		return err
	}
	defer lock.Close()
	// The input devices of a USB controller are ephemeral. VDUSE removes
	// each one when its guest closes it or exits, and they have no log.
	input := dev.Type == "input"
	if !input {
		if err := mountLogDir(name); err != nil {
			return fmt.Errorf("cannot mount the tmpfs for the in-flight log: %v", err)
		}
	}

	// A wlan or gpu device cannot be taken over by a new guest, so one that
	// an earlier guest left on the bus is removed. A net device stays, and
	// the guest reconnects to it.
	if dev.Type != "net" && !input {
		cleanup(name, dev.Type == "gpu")
	}

	cgroup, err := setupCgroup(name, dev)
	if errors.Is(err, errNotService) {
		warn("the guest runs without a cgroup of its own, since %v", err)
	} else if err != nil {
		return fmt.Errorf("cannot bound the guest's memory: %v", err)
	}

	master, slave, err := openPty()
	if err != nil {
		return fmt.Errorf("cannot create the guest's console: %v", err)
	}
	defer master.Close()

	cmd := exec.Command(launcherPath, guestArgs(name, dev, cgroup)...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	// The launcher's stderr is also the guest's, so it goes to the journal
	// through a filter, as the console does.
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer errRead.Close()
	cmd.Stderr = errWrite
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:    true,
		Pdeathsig: syscall.SIGKILL,
	}
	select {
	case <-sigs:
		errWrite.Close()
		return nil
	default:
	}
	err = cmd.Start()
	errWrite.Close()
	if err != nil {
		return err
	}
	slave.Close()

	errDone := make(chan struct{})
	go func() {
		defer close(errDone)
		journal := newLineLogger(name + " launcher")
		buf := make([]byte, 4096)
		for {
			n, err := errRead.Read(buf)
			if n > 0 {
				journal.Write(buf[:n])
			}
			if err != nil {
				journal.close()
				return
			}
		}
	}()

	console := newConsoleServer(master, cmd.Process)
	sock := consolePath(name)
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		warn("the console is not available: %v", err)
	} else {
		os.Chmod(sock, 0600)
		go console.serve(ln)
		defer func() {
			ln.Close()
			os.Remove(sock)
			console.close()
		}()
	}

	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		journal := newLineLogger(name)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				console.output(buf[:n])
				journal.Write(buf[:n])
			}
			if err != nil {
				journal.close()
				return
			}
		}
	}()

	var launcherGone atomic.Bool
	att := startAttacher(name, dev, &launcherGone)

	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		launcherGone.Store(true)
		exited <- err
	}()

	stopping, failed, released := false, false, false
	attFailed := att.failed
	var waitErr error
wait:
	for {
		select {
		case <-sigs:
			// A launcher that exited with the signal leaves no guest to
			// answer the host's reset, and the cleanup below removes the
			// device.
			select {
			case waitErr = <-exited:
				stopping = true
				break wait
			default:
			}
			if !stopping && input {
				// The guest's exit fails the host's messages to an input
				// device, which ends an add that waits for them. The
				// launcher kills the guest on a second signal.
				stopping = true
				logf("stopping the guest of %s", name)
				cmd.Process.Signal(syscall.SIGTERM)
				att.stop()
				continue
			}
			if !stopping {
				stopping = true
				// The host resets the device as it removes it, which the
				// guest answers while it still runs.
				att.stop()
				if dev.Type == "gpu" {
					waitReleased(name)
					released = true
				}
				if err := vdpa.Remove(name, launcherGone.Load()); err != nil {
					warn("%v", err)
				}
				logf("stopping the guest of %s", name)
			}
			cmd.Process.Signal(syscall.SIGTERM)
		case waitErr = <-exited:
			break wait
		case <-attFailed:
			// A guest whose device never reaches the host is stopped, so
			// that the service fails rather than waits.
			attFailed = nil
			if !stopping {
				stopping = true
				failed = true
				logf("stopping the guest of %s, whose device did not reach the host", name)
				att.stop()
				if !input {
					vdpa.Remove(name, launcherGone.Load())
				}
				cmd.Process.Signal(syscall.SIGTERM)
			}
		}
	}
	// A stop signal that came as the launcher exited is still a stop.
	select {
	case <-sigs:
		stopping = true
	default:
	}
	// VDUSE takes a device onto the bus without its guest, so one that the
	// attacher adds now waits for the message timeout, which is lowered.
	if !input && !vdpa.Attached(name) && vdpa.Exists(name) {
		sysfs.Write(filepath.Join("/sys/class/vduse", name, "msg_timeout"), "1")
	}
	att.stop()
	live := att.isLive()
	// The output ends when the launcher closes the pty and its stderr.
	timeout := time.After(5 * time.Second)
	for _, done := range []chan struct{}{outputDone, errDone} {
		select {
		case <-done:
		case <-timeout:
		}
	}

	// A GPU's guest that exited by itself while the display manager runs on
	// it leaves the display manager and its clients on the device, which
	// stop only once this service has stopped. The device stays on the bus,
	// and a transient unit switches the display manager back to the host's
	// driver, which removes it.
	if !stopping && dev.Type == "gpu" && displaySwitched(name) {
		logf("switching the display manager back from %s", name)
		if err := command.Run("systemd-run", "--no-block", "--collect", "--quiet",
			"--unit=invirtio-display-"+name, binPath, "display", "off", name); err != nil {
			warn("%v", err)
		}
	} else if !input && (stopping || dev.Type != "net" || !live || !vdpa.Attached(name)) {
		// A net device stays on the bus only if a live guest had it there
		// and it is still there.
		cleanup(name, dev.Type == "gpu" && !released)
	} else if vdpa.Attached(name) {
		logf("%s stays on the vDPA bus for the next guest", name)
	}
	if failed {
		return fmt.Errorf("the device of %s did not reach the host", name)
	}
	if stopping {
		return nil
	}
	if waitErr == nil {
		return fmt.Errorf("the guest of %s exited", name)
	}
	return fmt.Errorf("the guest of %s exited: %v", name, waitErr)
}

// lockDevice keeps a second supervisor from running the same device, which
// would remove the running guest's device and sockets.
func lockDevice(name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(runDir, name+".lock"), os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another invirtio run has %s, is %s running?", name, record.Unit(name))
	}
	return f, nil
}

// mountLogDir mounts the tmpfs that holds a device's in-flight log, unless it
// is mounted. It stays mounted when the guest exits, so that the next guest
// finds the log, and disable unmounts it.
func mountLogDir(name string) error {
	dir := logDir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if isMountPoint(dir) {
		return nil
	}
	return unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, logTmpfsOptions)
}

// isMountPoint reports whether dir is on another filesystem than its parent.
func isMountPoint(dir string) bool {
	var st, parent unix.Stat_t
	if unix.Stat(dir, &st) != nil || unix.Stat(filepath.Dir(dir), &parent) != nil {
		return false
	}
	return st.Dev != parent.Dev
}

// cleanup removes a device whose guest is gone from the host, once no
// process has its DRM nodes open if wait is set.
func cleanup(name string, wait bool) {
	if wait {
		waitReleased(name)
	}
	if err := vdpa.Remove(name, true); err != nil {
		warn("%v", err)
	}
	if err := vdpa.Destroy(name); err != nil {
		warn("%v", err)
	}
}

// attacher adds the device to the vDPA bus once the guest has created it
// and set up its queues.
type attacher struct {
	mu      sync.Mutex
	stopped bool
	// live is set when the device was on the bus and bound while the
	// launcher still ran. An add for a guest that has died waits for the
	// host's probe, which no guest answers, until after the launcher exits,
	// so it never sets live.
	live bool
	done chan struct{}
	// failed is closed when the device does not reach the host.
	failed chan struct{}
}

func startAttacher(name string, dev *record.Device, launcherGone *atomic.Bool) *attacher {
	a := &attacher{done: make(chan struct{}), failed: make(chan struct{})}
	typ := dev.Type
	if typ == "input" {
		go a.attachInputs(name, dev.Inputs, launcherGone)
		return a
	}
	go func() {
		defer close(a.done)
		ok := false
		defer func() {
			if !ok && !a.isStopped() {
				close(a.failed)
			}
		}()
		deadline := time.Now().Add(attachTimeout)
		var last error
		bounced := false
		for time.Now().Before(deadline) {
			a.mu.Lock()
			if a.stopped {
				a.mu.Unlock()
				return
			}
			if vdpa.Attached(name) {
				err := vdpa.BindVirtio(name)
				a.live = err == nil && !launcherGone.Load()
				a.mu.Unlock()
				if err != nil {
					warn("%s is on the vDPA bus, but not on virtio_vdpa: %v", name, err)
					return
				}
				ok = true
				if typ == "gpu" {
					card := waitCard(name)
					if card == "" {
						warn("%s is on the vDPA bus, but virtio_gpu registered no DRM card for it", name)
						ok = false
						return
					}
					logf("%s is on the vDPA bus, host DRM card %s", name, card)
				} else {
					logf("%s is on the vDPA bus, host interface %s",
						name, strings.Join(waitInterfaces(name), ", "))
				}
				notifyReady()
				return
			}
			// The backing of a GPU's 2D resources stays in the bounce
			// region, which VDUSE sizes before the first attach.
			if vdpa.Exists(name) && typ == "gpu" && !bounced {
				if err := sysfs.Write(filepath.Join("/sys/class/vduse", name, "bounce_size"),
					strconv.Itoa(gpuBounceSize)); err != nil {
					warn("cannot set the bounce region of %s to %d bytes: %v", name, gpuBounceSize, err)
				}
				bounced = true
			}
			if vdpa.Exists(name) {
				last = vdpa.Add(name)
			}
			a.mu.Unlock()
			time.Sleep(200 * time.Millisecond)
		}
		if last != nil {
			warn("cannot attach %s: %v", name, last)
		} else {
			warn("the guest did not create %s within %v", name, attachTimeout)
		}
	}()
	return a
}

// The bounce region of an input device in bytes, since the device's buffers
// are 8 bytes each.
const inputBounceSize = 1 << 20

// attachInputs attaches the input devices <name>.<n>, and the disks
// <name>.disk<n> or file systems <name>.fs<n>, that the guest of a USB
// controller creates, as they appear, until it is stopped. A device's type
// and whether it is ephemeral come from VDUSE, not from its name, which the
// guest chooses. The service is ready once the guest exports a device for
// each ID in want. After attachTimeout, it is ready with a warning if any
// exported device has become a host input device, since a guest that lacks a
// host driver's changes to a device's ID still drives the others, and fails
// otherwise. A device that refuses the add, since its guest has not set up
// its queues, is tried again less often each time.
func (a *attacher) attachInputs(name string, want []string, launcherGone *atomic.Bool) {
	defer close(a.done)
	a.mu.Lock()
	a.live = !launcherGone.Load()
	a.mu.Unlock()
	// No vdpa dev del follows a stop, so the lock is not held across an
	// add, and a stop waits for one add at most.
	deadline := time.Now().Add(attachTimeout)
	ready, exported := false, false
	announced := map[string]bool{}
	failures := map[string]int{}
	retry := map[string]time.Time{}
	for {
		paths, _ := filepath.Glob(filepath.Join("/sys/class/vduse", name+".*"))
		for _, p := range paths {
			if a.isStopped() {
				return
			}
			// Past the deadline, the service is ready or fails before
			// another add.
			if !ready && time.Now().After(deadline) {
				break
			}
			n := filepath.Base(p)
			id, _ := sysfs.Read(filepath.Join(p, "device_id"))
			eph, _ := sysfs.Read(filepath.Join(p, "ephemeral"))
			disk, fsdev := id == "2", id == "26"
			if (id != "18" && !disk && !fsdev) || eph != "1" {
				continue
			}
			if !vdpa.Attached(n) {
				if time.Now().Before(retry[n]) {
					continue
				}
				// VDUSE takes the setting only before the device is on the
				// bus. A disk or a file system keeps VDUSE's default bounce
				// region.
				if !disk && !fsdev {
					sysfs.Write(filepath.Join(p, "bounce_size"), strconv.Itoa(inputBounceSize))
				}
				if vdpa.Add(n) != nil {
					failures[n]++
					retry[n] = time.Now().Add(100 * time.Millisecond << min(failures[n], 6))
					continue
				}
				delete(failures, n)
				delete(retry, n)
				announced[n] = false
			}
			if err := vdpa.BindVirtio(n); err != nil {
				continue
			}
			if !announced[n] {
				announced[n] = true
				if disk {
					logf("%s is on the vDPA bus, host disk %s", n, diskName(n, true))
				} else if fsdev {
					logf("%s is on the vDPA bus, a file system that mount -t virtiofs -o nosuid,nodev %s <dir> mounts", n, n)
				} else {
					logf("%s is on the vDPA bus, host input device %s", n, inputName(n, true))
				}
			}
		}
		for n := range announced {
			if !vdpa.Exists(n) {
				delete(announced, n)
			}
		}
		for n := range failures {
			if !vdpa.Exists(n) {
				delete(failures, n)
				delete(retry, n)
			}
		}
		if a.isStopped() {
			return
		}
		missing, have := missingInputs(name, want)
		exported = exported || have > 0
		if !ready && len(missing) == 0 {
			ready = true
			notifyReady()
		}
		if !ready && time.Now().After(deadline) {
			list := strings.Join(missing, ", ")
			if !exported {
				warn("the guest did not export the input devices %s within %v", list, attachTimeout)
				close(a.failed)
				return
			}
			warn("the guest did not export the input devices %s within %v, but exported others", list, attachTimeout)
			ready = true
			notifyReady()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// missingInputs returns the IDs in want, as vendor:product, that no input
// device of a USB controller's guest has on the host, and the number of
// those host input devices.
func missingInputs(name string, want []string) ([]string, int) {
	have := map[string]bool{}
	nodes, _ := filepath.Glob(filepath.Join("/sys/bus/vdpa/devices", name+".*", "virtio*", "input", "input*"))
	for _, n := range nodes {
		vendor, err1 := sysfs.Read(filepath.Join(n, "id", "vendor"))
		product, err2 := sysfs.Read(filepath.Join(n, "id", "product"))
		if err1 == nil && err2 == nil {
			have[vendor+":"+product] = true
		}
	}
	var missing []string
	for _, w := range want {
		if !have[w] {
			missing = append(missing, w)
		}
	}
	return missing, len(nodes)
}

// diskName returns the host disk that virtio_blk made for a VDUSE device,
// with its size and whether it is read-only, or "none". With wait, it gives
// virtio_blk a moment to probe.
func diskName(vduse string, wait bool) string {
	for i := 0; ; i++ {
		disks, _ := filepath.Glob(filepath.Join("/sys/bus/vdpa/devices", vduse, "virtio*/block/*"))
		for _, d := range disks {
			sectors, err := sysfs.Read(filepath.Join(d, "size"))
			if err != nil {
				continue
			}
			n, _ := strconv.ParseInt(sectors, 10, 64)
			desc := fmt.Sprintf("/dev/%s (%s", filepath.Base(d), formatSize(n*512))
			if ro, _ := sysfs.Read(filepath.Join(d, "ro")); ro == "1" {
				desc += ", read-only"
			}
			return desc + ")"
		}
		if !wait || i == 10 {
			return "none"
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// inputName returns the name of the host input device that virtio_input made
// for a VDUSE device, or "none". With wait, it gives virtio_input a moment to
// probe.
func inputName(vduse string, wait bool) string {
	for i := 0; ; i++ {
		files, _ := filepath.Glob(filepath.Join("/sys/bus/vdpa/devices", vduse, "virtio*/input/input*/name"))
		for _, f := range files {
			if n, err := sysfs.Read(f); err == nil {
				return printable(n)
			}
		}
		if !wait || i == 10 {
			return "none"
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *attacher) isStopped() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopped
}

func (a *attacher) isLive() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.live
}

// stop waits for an attach in progress, and no attach starts after it.
func (a *attacher) stop() {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	<-a.done
}

// The size of a GPU's bounce region, in bytes, of which virtio_gpu lets the
// backing of 2D resources take half.
const gpuBounceSize = 256 << 20

// waitCard gives virtio_gpu a moment to register a device's DRM card, and
// returns its name, or "".
func waitCard(name string) string {
	for i := 0; i < 100; i++ {
		cards, _ := filepath.Glob(filepath.Join("/sys/bus/vdpa/devices", name, "drm", "card*"))
		if len(cards) > 0 {
			return filepath.Base(cards[0])
		}
		time.Sleep(100 * time.Millisecond)
	}
	return ""
}

// waitReleased waits until no process has the DRM nodes of a GPU's device
// open, for up to a minute, since removing virtio_gpu's device from under an
// open file breaks the host.
func waitReleased(name string) {
	var pids []string
	for i := 0; i < 600; i++ {
		if pids = drmHolders(name); len(pids) == 0 {
			return
		}
		if i == 0 {
			logf("waiting for the processes %s to close the DRM nodes of %s", strings.Join(pids, ", "), name)
		}
		time.Sleep(100 * time.Millisecond)
	}
	warn("the processes %s still have the DRM nodes of %s open", strings.Join(pids, ", "), name)
}

// drmHolders returns the processes that have a DRM node of a device open, by
// the nodes' device numbers.
func drmHolders(name string) []string {
	nodes := map[uint64]bool{}
	files, _ := filepath.Glob(filepath.Join("/sys/bus/vdpa/devices", name, "drm", "*", "dev"))
	for _, f := range files {
		var major, minor uint32
		if data, err := os.ReadFile(f); err == nil {
			if _, err := fmt.Sscanf(string(data), "%d:%d", &major, &minor); err == nil {
				nodes[unix.Mkdev(major, minor)] = true
			}
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var pids []string
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	for _, fd := range fds {
		var st unix.Stat_t
		if unix.Stat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || !nodes[st.Rdev] {
			continue
		}
		if pid := strings.Split(fd, "/")[2]; !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}
	return pids
}

// notifyReady tells systemd that the device is on the host, which a service
// of Type=notify waits for.
func notifyReady() {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return
	}
	if sock[0] == '@' {
		sock = "\x00" + sock[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		warn("cannot tell systemd that the device is ready: %v", err)
		return
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("READY=1")); err != nil {
		warn("cannot tell systemd that the device is ready: %v", err)
	}
}

// waitInterfaces gives the host's driver a moment to make its interface.
func waitInterfaces(name string) []string {
	for i := 0; i < 50; i++ {
		if nets := vdpa.HostInterfaces(name); len(nets) > 0 {
			return nets
		}
		time.Sleep(100 * time.Millisecond)
	}
	return []string{"none"}
}

var errNotService = errors.New("invirtio run is not running as the service")

// setupCgroup gives the guest a cgroup of its own below the service's,
// which systemd delegates, so that memory.max bounds all the memory the
// guest pins. systemd starts the supervisor in the subgroup supervisor, so
// that the service's cgroup holds no processes and can enable controllers
// for its children. A host without swap accounting has no memory.swap.max.
func setupCgroup(name string, dev *record.Device) (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	var rel string
	for _, line := range strings.Split(string(data), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			rel = p
		}
	}
	if !strings.HasSuffix(rel, "/"+record.Unit(name)+"/supervisor") {
		return "", errNotService
	}
	base := filepath.Join("/sys/fs/cgroup", filepath.Dir(rel))
	limit, err := dev.CgroupLimit()
	if err != nil {
		return "", err
	}

	guest := filepath.Join(base, "guest")
	if err := os.Mkdir(guest, 0755); err != nil && !os.IsExist(err) {
		return "", err
	}
	steps := []struct {
		file, value string
		optional    bool
	}{
		{filepath.Join(base, "cgroup.subtree_control"), "+memory +pids", false},
		{filepath.Join(guest, "memory.max"), strconv.FormatInt(limit, 10), false},
		{filepath.Join(guest, "memory.swap.max"), "0", true},
		{filepath.Join(guest, "pids.max"), "4096", false},
	}
	for _, s := range steps {
		err := sysfs.Write(s.file, s.value)
		if s.optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("%s: %v", s.file, err)
		}
	}
	return guest, nil
}

// stdoutMu keeps the supervisor's messages and the guest's console lines,
// which go to the journal through stdout, from interleaving.
var stdoutMu sync.Mutex

func logf(format string, args ...any) {
	msg := oneLine(fmt.Sprintf(format, args...))
	if journalStdout {
		msg = "<5>" + msg
	}
	stdoutMu.Lock()
	defer stdoutMu.Unlock()
	fmt.Fprintln(os.Stdout, msg)
}

// lineLogger writes the guest's console to the journal a line at a time,
// without control characters or escape sequences, which the guest chooses.
// Text must be valid UTF-8, and the C1 controls are dropped, since
// journalctl can show a line as it is.
type lineLogger struct {
	prefix  string
	line    []byte
	pending []byte
	escape  bool
	csi     bool
	out     io.Writer
}

const maxLogLine = 1024

func newLineLogger(name string) *lineLogger {
	return &lineLogger{prefix: name + ": ", out: os.Stdout}
}

func (l *lineLogger) Write(p []byte) {
	for _, b := range p {
		l.feed(b)
	}
}

// close writes a last line that has no newline.
func (l *lineLogger) close() {
	if len(l.line) > 0 {
		l.flush()
	}
}

func (l *lineLogger) feed(b byte) {
	if len(l.pending) > 0 || (b >= 0x80 && !l.escape && !l.csi) {
		l.pending = append(l.pending, b)
		if !utf8.FullRune(l.pending) {
			return
		}
		r, size := utf8.DecodeRune(l.pending)
		rest := append([]byte(nil), l.pending[size:]...)
		if (r != utf8.RuneError || size > 1) && r > 0x9f {
			if len(l.line)+size > maxLogLine {
				l.flush()
			}
			l.line = append(l.line, l.pending[:size]...)
		}
		l.pending = l.pending[:0]
		for _, c := range rest {
			l.feed(c)
		}
		return
	}
	switch {
	case l.csi:
		l.csi = b < 0x40 || b > 0x7e
	case l.escape:
		l.escape = false
		l.csi = b == '['
	case b == 0x1b:
		l.escape = true
	case b == '\n':
		l.flush()
	case b == '\t' || (b >= 0x20 && b < 0x7f):
		// A long line is split, so that the guest cannot hide the next
		// message behind it.
		if len(l.line) == maxLogLine {
			l.flush()
		}
		l.line = append(l.line, b)
	}
}

// flush writes a line with one write, so that no other message lands in it.
func (l *lineLogger) flush() {
	line := make([]byte, 0, len(l.prefix)+len(l.line)+4)
	if journalStdout {
		line = append(line, "<7>"...)
	}
	line = append(line, l.prefix...)
	line = append(line, l.line...)
	line = append(line, '\n')
	stdoutMu.Lock()
	l.out.Write(line)
	stdoutMu.Unlock()
	l.line = l.line[:0]
}
