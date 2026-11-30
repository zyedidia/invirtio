package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"invirtio/internal/harness"
	"invirtio/internal/mconsole"
	"invirtio/internal/vdpa"
)

func init() {
	register("test-input", "test the VDUSE virtio-input backend", cmdTestInput)
}

const inputPrefix = "vin-test"

// The devices that input-guest-test creates, in its order.
var inputDevNames = []string{
	"InvirtIO test keyboard", "InvirtIO test mouse",
	"InvirtIO test touchscreen", "InvirtIO test gamepad",
}

// Event types and codes from linux/input-event-codes.h.
const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02
	evAbs = 0x03
	evLed = 0x11

	synReport = 0

	ledCapsl   = 0x01
	ledKana    = 0x04
	ledSuspend = 0x06
	ledMisc    = 0x08

	keyI   = 23
	keyN   = 49
	keyV   = 47
	keyR   = 19
	keyT   = 20
	keyO   = 24
	keyF23 = 193
	keyF24 = 194

	btnLeft  = 0x110
	btnSouth = 0x130
	btnTouch = 0x14a

	relX     = 0x00
	relWheel = 0x08

	absMTPositionX  = 0x35
	absMTTrackingID = 0x39

	inputPropDirect = 0x01
	busUSB          = 0x03
)

type inputEvent struct {
	Type  uint16
	Code  uint16
	Value int32
}

// inputDev is a host input device that virtio_input made for one of the
// guest's devices.
type inputDev struct {
	vduse string
	node  string
	name  string
	fd    int
}

type inputSuite struct {
	harness.Checker
	out      string
	guestDir string
	mc       string
	cycles   int
	bench    int
	guest    *harness.Guest
	devs     map[string]*inputDev
}

func cmdTestInput(args []string) error {
	root := harness.RepoRoot()
	fs := newFlags("test-input", `
usage: invirtio-test test-input [options]

Test the VDUSE virtio-input backend without a USB controller. The guest runs
under the launcher with -e input,`+inputPrefix+`, and its init,
input-guest-test, creates a keyboard, a mouse, a touchscreen and a gamepad
with uinput, which the backend exports as ephemeral virtio-input devices.
The test attaches each device and checks, through the host's evdev nodes:

  identity  the names, IDs, properties and absolute ranges match the guest's
  events    each device's script arrives in order, frame by frame
  status    Caps Lock set on the host reaches the guest's keyboard
  hotplug   devices removed in the guest disappear from the host and come
            back, -cycles times, leaving only the live devices
  death     after the guest is killed, every device disappears from the host

With -bench, it also measures the round trip from an LED write on the host
to the guest's answering key press. Build the guest with
scripts/invirtio-build-guest.sh -t input-test. Run as root on the
linux-host kernel, with a vduse module that allows ephemeral virtio-input
devices.`)
	guest := fs.String("guest", filepath.Join(root, "linux-uml/build-input-test"), "the build directory of the guest")
	out := fs.String("out", filepath.Join(root, "build/test-input"), "the output directory")
	cycles := fs.Int("cycles", 50, "the number of hotplug cycles")
	bench := fs.Int("bench", 0, "measure this many LED to key round trips")
	fs.Parse(args)
	if fs.NArg() != 0 {
		fs.Usage()
		os.Exit(2)
	}
	requireRoot()

	harness.KillGuestsOnSignal()
	s := &inputSuite{guestDir: *guest, cycles: *cycles, bench: *bench}
	var err error
	if s.out, err = filepath.Abs(*out); err != nil {
		return err
	}
	if err := os.MkdirAll(s.out, 0755); err != nil {
		return err
	}
	if err := harness.Modprobe("vduse", "virtio_vdpa", "virtio_input"); err != nil {
		return err
	}
	mark := harness.KernelMark()
	defer s.closeDevs()

	if !s.start() {
		return s.Report()
	}
	s.testIdentity()
	s.testEvents()
	s.testStatus()
	s.testHotplug()
	if s.bench > 0 {
		s.testBench()
	}
	s.checkCounters()
	s.testDeath()

	warns := harness.Warnings(harness.KernelLogSince(mark))
	s.Check(len(warns) == 0, "the host logs no warnings: %s", strings.Join(warns, "; "))
	return s.Report()
}

func (s *inputSuite) start() bool {
	s.mc = filepath.Join(s.out, "mconsole")
	os.Remove(s.mc)
	argv := []string{
		filepath.Join(harness.RepoRoot(), "build/invirtio-launch"),
		"-u", "nobody", "-t", "20", "-s", s.mc,
		"-i", filepath.Join(s.guestDir, "initramfs/initramfs.cpio"),
		"-e", "input," + inputPrefix,
		filepath.Join(s.guestDir, "linux"), "mem=256M",
		"vduse_input.match=all",
	}
	g, err := harness.StartGuest(filepath.Join(s.out, "guest.log"), argv...)
	if !s.Check(err == nil, "the guest starts%s", errSuffix(err)) {
		return false
	}
	s.guest = g
	if !s.Check(g.WaitFor("input-guest-test: ready", 60*time.Second), "the guest's test program starts") {
		g.Kill()
		return false
	}
	return s.attachAll(len(inputDevNames), 20*time.Second)
}

// vduseDevices returns the names of the guest's devices on the host.
func vduseDevices() []string {
	var names []string
	for _, p := range harness.Glob("/sys/class/vduse/" + inputPrefix + ".*") {
		names = append(names, filepath.Base(p))
	}
	sort.Strings(names)
	return names
}

// attachAll attaches every device of the guest that is not yet attached,
// as the udev rule does, and opens the evdev node of each, until n of them
// have nodes.
func (s *inputSuite) attachAll(n int, timeout time.Duration) bool {
	s.closeDevs()
	s.devs = map[string]*inputDev{}
	ok := harness.Wait(func() bool {
		for _, name := range vduseDevices() {
			if _, ok := s.devs[name]; ok {
				continue
			}
			if !vdpa.Attached(name) {
				// A device whose queues are not set up yet refuses.
				if harness.Attach(name) != nil {
					continue
				}
			}
			nodes := harness.Glob("/sys/bus/vdpa/devices/" + name + "/virtio*/input/input*/event*")
			if len(nodes) == 0 {
				continue
			}
			node := "/dev/input/" + filepath.Base(nodes[0])
			fd, err := unix.Open(node, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			// The test's own typing, clicks and touches stay out of the
			// host's console and desktop.
			if err := unix.IoctlSetInt(fd, evdevGrab, 1); err != nil {
				unix.Close(fd)
				continue
			}
			s.devs[name] = &inputDev{vduse: name, node: node, name: evdevName(fd), fd: fd}
		}
		return len(s.devs) >= n
	}, timeout, 100*time.Millisecond)
	return s.Check(ok, "%d devices appear on the host and are attached (have %d: %v)", n, len(s.devs), vduseDevices())
}

func (s *inputSuite) closeDevs() {
	for _, d := range s.devs {
		unix.Close(d.fd)
	}
	s.devs = nil
}

// dev returns the host device of the guest's device with this name.
func (s *inputSuite) dev(name string) *inputDev {
	for _, d := range s.devs {
		if d.name == name {
			return d
		}
	}
	return nil
}

// EVIOCGRAB is _IOW('E', 0x90, int).
const evdevGrab = 0x40044590

func ioc(dir, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | 'E'<<8 | nr
}

func evdevIoctl(fd int, req uintptr, buf []byte) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0])))
	if e != 0 {
		return e
	}
	return nil
}

func evdevName(fd int) string {
	buf := make([]byte, 256)
	if evdevIoctl(fd, ioc(2, 0x06, 256), buf) != nil {
		return ""
	}
	if i := strings.IndexByte(string(buf), 0); i >= 0 {
		buf = buf[:i]
	}
	return string(buf)
}

func (s *inputSuite) testIdentity() {
	for i, name := range inputDevNames {
		d := s.dev(name)
		if !s.Check(d != nil, "identity: the host has a device named %q", name) {
			continue
		}
		id := make([]byte, 8)
		if s.Check(evdevIoctl(d.fd, ioc(2, 0x02, 8), id) == nil, "identity: EVIOCGID on %s", d.node) {
			bus := binary.LittleEndian.Uint16(id[0:])
			vendor := binary.LittleEndian.Uint16(id[2:])
			product := binary.LittleEndian.Uint16(id[4:])
			s.Check(bus == busUSB && vendor == 0x1d6b && product == uint16(0x100+i),
				"identity: %s has bus %#x vendor %#x product %#x", name, bus, vendor, product)
		}
	}
	if d := s.dev(inputDevNames[2]); d != nil {
		prop := make([]byte, 4)
		if s.Check(evdevIoctl(d.fd, ioc(2, 0x09, 4), prop) == nil, "identity: EVIOCGPROP") {
			s.Check(prop[0]&(1<<inputPropDirect) != 0, "identity: the touchscreen has INPUT_PROP_DIRECT")
		}
		abs := make([]byte, 24)
		if s.Check(evdevIoctl(d.fd, ioc(2, 0x40+absMTPositionX, 24), abs) == nil, "identity: EVIOCGABS") {
			min := int32(binary.LittleEndian.Uint32(abs[4:]))
			max := int32(binary.LittleEndian.Uint32(abs[8:]))
			res := int32(binary.LittleEndian.Uint32(abs[20:]))
			s.Check(min == 0 && max == 4095 && res == 16,
				"identity: ABS_MT_POSITION_X is [%d, %d] with resolution %d", min, max, res)
		}
	}
}

// writeEvent writes an event and a SYN_REPORT to a host device, which the
// input core passes to virtio_input's status queue for LEDs.
func writeEvent(d *inputDev, typ, code uint16, value int32) error {
	buf := make([]byte, 48)
	put := func(b []byte, t, c uint16, v int32) {
		binary.LittleEndian.PutUint16(b[16:], t)
		binary.LittleEndian.PutUint16(b[18:], c)
		binary.LittleEndian.PutUint32(b[20:], uint32(v))
	}
	put(buf[0:24], typ, code, value)
	put(buf[24:48], evSyn, synReport, 0)
	_, err := unix.Write(d.fd, buf)
	return err
}

// readEvents reads a device's events until stop returns true for one, or
// the timeout passes.
func readEvents(d *inputDev, timeout time.Duration, stop func(inputEvent) bool) ([]inputEvent, bool) {
	var evs []inputEvent
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 24*64)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return evs, false
		}
		pfd := []unix.PollFd{{Fd: int32(d.fd), Events: unix.POLLIN}}
		if _, err := unix.Poll(pfd, int(left/time.Millisecond)+1); err != nil && err != syscall.EINTR {
			return evs, false
		}
		n, err := unix.Read(d.fd, buf)
		if err != nil {
			continue
		}
		for off := 0; off+24 <= n; off += 24 {
			ev := inputEvent{
				Type:  binary.LittleEndian.Uint16(buf[off+16:]),
				Code:  binary.LittleEndian.Uint16(buf[off+18:]),
				Value: int32(binary.LittleEndian.Uint32(buf[off+20:])),
			}
			evs = append(evs, ev)
			if stop != nil && stop(ev) {
				return evs, true
			}
		}
	}
}

// drain discards the events that wait on every device.
func (s *inputSuite) drain() {
	for _, d := range s.devs {
		readEvents(d, 50*time.Millisecond, nil)
	}
}

func filterEvents(evs []inputEvent, typ uint16) []inputEvent {
	var out []inputEvent
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (s *inputSuite) testEvents() {
	kbd, mouse, touch, pad := s.dev(inputDevNames[0]), s.dev(inputDevNames[1]), s.dev(inputDevNames[2]), s.dev(inputDevNames[3])
	if kbd == nil || mouse == nil || touch == nil || pad == nil {
		s.Check(false, "events: every device is present")
		return
	}
	s.drain()
	if !s.Check(writeEvent(kbd, evLed, ledMisc, 1) == nil, "events: LED_MISC is written to the keyboard") {
		return
	}
	evs, ok := readEvents(kbd, 10*time.Second, func(ev inputEvent) bool {
		return ev.Type == evKey && ev.Code == keyF23 && ev.Value == 0
	})
	s.Check(ok, "events: the keyboard's script ends with KEY_F23")
	want := []uint16{keyI, keyN, keyV, keyI, keyR, keyT, keyI, keyO, keyF23}
	var got []uint16
	for _, ev := range filterEvents(evs, evKey) {
		if ev.Value == 1 {
			got = append(got, ev.Code)
		}
	}
	s.Check(fmt.Sprint(got) == fmt.Sprint(want), "events: the keyboard types %v (got %v)", want, got)
	// Every key event is followed by a SYN_REPORT before the next key.
	frames := 0
	for _, ev := range evs {
		if ev.Type == evSyn && ev.Code == synReport {
			frames++
		}
	}
	s.Check(frames >= 2*len(want), "events: the keyboard's events come in %d frames", frames)

	mevs, _ := readEvents(mouse, time.Second, nil)
	rel := filterEvents(mevs, evRel)
	s.Check(len(rel) == 5 && rel[0].Code == relX && rel[0].Value == 10 && rel[4].Code == relWheel,
		"events: the mouse moves in a square and scrolls (%v)", rel)
	keys := filterEvents(mevs, evKey)
	s.Check(len(keys) == 2 && keys[0].Code == btnLeft, "events: the mouse clicks (%v)", keys)

	tevs, _ := readEvents(touch, time.Second, nil)
	ids := 0
	for _, ev := range filterEvents(tevs, evAbs) {
		if ev.Code == absMTTrackingID {
			ids++
		}
	}
	s.Check(ids == 4, "events: two touches start and end (%d tracking IDs)", ids)
	tk := filterEvents(tevs, evKey)
	s.Check(len(tk) == 2 && tk[0].Code == btnTouch, "events: the touchscreen reports BTN_TOUCH (%v)", tk)

	pevs, _ := readEvents(pad, time.Second, nil)
	pk := filterEvents(pevs, evKey)
	s.Check(len(pk) == 2 && pk[0].Code == btnSouth, "events: the gamepad presses BTN_SOUTH (%v)", pk)
	s.Check(len(filterEvents(pevs, evAbs)) == 4, "events: the gamepad's sticks move and return")

	writeEvent(kbd, evLed, ledMisc, 0)
}

func (s *inputSuite) testStatus() {
	kbd := s.dev(inputDevNames[0])
	if kbd == nil {
		return
	}
	before := strings.Count(s.guest.Log(), "capslock 1")
	writeEvent(kbd, evLed, ledCapsl, 1)
	ok := harness.Wait(func() bool { return strings.Count(s.guest.Log(), "capslock 1") > before },
		5*time.Second, 50*time.Millisecond)
	s.Check(ok, "status: Caps Lock set on the host reaches the guest's keyboard")
	writeEvent(kbd, evLed, ledCapsl, 0)
}

func (s *inputSuite) testHotplug() {
	for i := 0; i < s.cycles; i++ {
		kbd := s.dev(inputDevNames[0])
		if !s.Check(kbd != nil, "hotplug %d: the keyboard is present", i) {
			return
		}
		before := strings.Count(s.guest.Log(), "input-guest-test: recreated")
		writeEvent(kbd, evLed, ledSuspend, 1)
		if !s.Check(harness.Wait(func() bool {
			return strings.Count(s.guest.Log(), "input-guest-test: recreated") > before
		}, 10*time.Second, 50*time.Millisecond), "hotplug %d: the guest recreates its devices", i) {
			return
		}
		// Evdev fails reads with ENODEV once the device is gone.
		gone := harness.Wait(func() bool {
			buf := make([]byte, 24*64)
			for _, d := range s.devs {
				for {
					_, err := unix.Read(d.fd, buf)
					if err == unix.ENODEV {
						break
					}
					if err != nil {
						return false
					}
				}
			}
			return true
		}, 5*time.Second, 20*time.Millisecond)
		if !s.Check(gone, "hotplug %d: the removed devices disappear from the host", i) {
			return
		}
		if !s.attachAll(len(inputDevNames), 10*time.Second) {
			return
		}
	}
	s.Check(len(vduseDevices()) == len(inputDevNames),
		"hotplug: after %d cycles only the live devices exist (%v)", s.cycles, vduseDevices())
}

func (s *inputSuite) testBench() {
	kbd := s.dev(inputDevNames[0])
	if kbd == nil {
		return
	}
	s.drain()
	var rtts []time.Duration
	for i := 0; i < s.bench; i++ {
		start := time.Now()
		if writeEvent(kbd, evLed, ledKana, int32((i+1)%2)) != nil {
			break
		}
		_, ok := readEvents(kbd, 2*time.Second, func(ev inputEvent) bool {
			return ev.Type == evKey && ev.Code == keyF24 && ev.Value == 0
		})
		if !ok {
			break
		}
		rtts = append(rtts, time.Since(start))
	}
	if !s.Check(len(rtts) == s.bench, "bench: %d of %d round trips complete", len(rtts), s.bench) || len(rtts) == 0 {
		return
	}
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	pct := func(p float64) time.Duration { return rtts[int(p*float64(len(rtts)-1))] }
	fmt.Printf("bench: LED to key round trip over %d: p50 %v, p99 %v, max %v\n",
		len(rtts), pct(0.5), pct(0.99), rtts[len(rtts)-1])
}

// checkCounters reads the guest's VDUSE counters through the mconsole,
// since the guest's init is the test program, with no shell on the console.
func (s *inputSuite) checkCounters() {
	text, err := mconsole.Request(s.mc, "proc vduse_guest")
	if !s.Check(err == nil, "the guest's counters can be read%s", errSuffix(err)) {
		return
	}
	os.WriteFile(filepath.Join(s.out, "vduse_guest.txt"), []byte(text), 0644)
	for _, name := range []string{"bad_desc", "frames_dropped", "start_errors", "inject_errors", "bad_requests", "iova_map_errors"} {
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

func (s *inputSuite) testDeath() {
	pid := harness.UMLPid(s.guest.Pid())
	if !s.Check(pid > 0, "death: the guest's UML process is found") {
		s.guest.Kill()
		return
	}
	s.closeDevs()
	syscall.Kill(pid, syscall.SIGKILL)
	gone := harness.Wait(func() bool { return len(vduseDevices()) == 0 }, 10*time.Second, 50*time.Millisecond)
	s.Check(gone, "death: every device disappears from the host after the guest is killed (%v)", vduseDevices())
	s.guest.Wait(30 * time.Second)
	s.guest.Kill()
}
