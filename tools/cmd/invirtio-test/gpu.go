package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"invirtio/internal/harness"
)

func init() {
	register("test-gpu", "test the VDUSE virtio-gpu backend against the host's virtio_gpu", cmdTestGpu)
}

const (
	gpuName = "vgpu-test"
	// The DRM capset, VIRTIO_GPU_CAPSET_DRM, and its size.
	gpuCapsetDRM  = 6
	gpuCapsetSize = 592
	// Virglrenderer's context type for amdgpu.
	gpuContextAmdgpu = 2
	// The size of Mesa's shared memory buffer, blob 0, and the offset of
	// its responses, which the guest writes into the buffer's header.
	gpuShmemSize      = 0x4000
	gpuShmemRspOffset = 88
)

// The virtio_gpu ioctls, DRM_IOWR(DRM_COMMAND_BASE + nr, size).
func drmIOWR(nr, size uintptr) uintptr {
	return 3<<30 | size<<16 | 'd'<<8 | (0x40 + nr)
}

var (
	virtgpuMap                = drmIOWR(0x01, 16)
	virtgpuGetparam           = drmIOWR(0x03, 16)
	virtgpuResourceCreate     = drmIOWR(0x04, 56)
	virtgpuGetCaps            = drmIOWR(0x09, 24)
	virtgpuResourceCreateBlob = drmIOWR(0x0a, 48)
	virtgpuContextInit        = drmIOWR(0x0b, 16)
	// DRM_IOCTL_PRIME_HANDLE_TO_FD, DRM_IOWR(0x2d, struct drm_prime_handle).
	drmPrimeHandleToFD uintptr = 3<<30 | 12<<16 | 'd'<<8 | 0x2d
)

// The blob arguments of DRM_IOCTL_VIRTGPU_RESOURCE_CREATE_BLOB.
const (
	virtgpuBlobMemHost3D    = 2
	virtgpuBlobFlagMappable = 1
)

// IORING_REGISTER_BUFFERS, and the size of struct io_uring_params.
const (
	ioringRegisterBuffers = 0
	ioringParamsSize      = 120
)

// The parameters of DRM_IOCTL_VIRTGPU_GETPARAM.
const (
	virtgpuParam3D           = 1
	virtgpuParamResourceBlob = 3
	virtgpuParamHostVisible  = 4
	virtgpuParamContextInit  = 6
	virtgpuParamCapsetIDs    = 7
)

// The parameters of DRM_IOCTL_VIRTGPU_CONTEXT_INIT.
const (
	virtgpuContextCapsetID = 1
	virtgpuContextNumRings = 2
)

// gpuGuestCounters are the backend's error counters, which stay at zero
// in the tests that send no commands that the device refuses.
var gpuGuestCounters = []string{"invalid_commands"}

// The size of the device's bounce region, in bytes, which holds the
// backing of 2D resources besides the virtqueues' buffers.
const gpuBounceSize = 256 << 20

type gpuTest struct {
	name  string
	about string
	run   func(*gpuSuite)
}

var gpuTests = []gpuTest{
	{"probe", "virtio_gpu probes a device with virgl, blobs, context init and the DRM capset, and no scanouts", gpuTestProbe},
	{"contexts", "host processes create and destroy DRM contexts, and the device serves new ones after a reset", gpuTestContexts},
	{"virgl", "the device refuses virgl resources and contexts, and keeps serving", gpuTestVirgl},
	{"map", "the shared memory buffer maps through the DRM fd and a dma-buf, and the guest's exit revokes both", gpuTestMap},
	{"mesa", "RADV from scripts/mesa-build.sh finds the render node", gpuTestMesa},
	{"native", "with -device, RADV and radeonsi drive the iGPU through native context", gpuTestNative},
	{"render", "with -device, vkmark renders headless through RADV and native context", gpuTestRender},
	{"share", "with -device, two processes share a buffer through a dma-buf and use it on the GPU", gpuTestShare},
	{"evict", "with -device, a host-visible buffer keeps its contents across evictions from GTT, or with -vram from VRAM, in the guest", gpuTestEvict},
	{"pressure", "with -device, host-visible buffers that exceed GTT, or with -vram visible VRAM, keep their contents while the guest evicts them on its own", gpuTestPressure},
	{"bandwidth", "with -device, measures the CPU's bandwidth to a host-visible buffer in GTT, or with -vram in visible VRAM", gpuTestBandwidth},
	{"display", "with -device and a monitor on the iGPU, GPU-rendered frames flip on the guest's connector at its refresh rate, under a moving cursor", gpuTestDisplay},
	{"dumb", "with -device and a monitor on the iGPU, a dumb buffer and a dumb cursor show on the guest's connector, and the guest copies their damage from the bounce region", gpuTestDumb},
	{"weston", "with -device and a monitor on the iGPU, weston shows weston-simple-egl on the guest's connector through native context", gpuTestWeston},
	{"display-bench", "with -device and a monitor on the iGPU, vkmark renders its scenes on the guest's connector through KMS", gpuTestDisplayBench},
	{"gl-bench", "with -device and a monitor on the iGPU, glmark2 renders its scenes off-screen through radeonsi", gpuTestGLBench},
	{"gl-display-bench", "with -device and a monitor on the iGPU, glmark2 renders its scenes through radeonsi on the guest's connector", gpuTestGLDisplayBench},
	{"teardown", "with -device and a monitor on the iGPU, the device is removed while virtio_gpu frees the host-visible buffers of a process that just exited, and the host's kernel logs no warning", gpuTestTeardown},
	{"deqp", "with -device, dEQP's synchronization and external memory tests pass through native context", gpuTestDeqp},
}

type gpuSuite struct {
	harness.Checker
	build string
	out   string
	// device is the GPU's PCI address with its vfio_uml options, or "" for
	// a guest without a GPU.
	device string
	// mesa is the prefix of the Mesa that scripts/mesa-build.sh built.
	mesa string
	// vram sets the backend's vram option, which places mappable BOs in
	// CPU-visible VRAM when Mesa asks for VRAM.
	vram bool
	// The test that runs, its directory, the directory of its in-flight
	// log, and the guests it started, which a second signal kills. Ctx ends
	// on a signal.
	dir    string
	logDir string
	mu     sync.Mutex
	guests []*harness.Guest
	ctx    context.Context
	// stuck is set when a file of the device stays open, after an ioctl
	// that did not return or in another process. Removing virtio_gpu while
	// a file is open breaks the host, so the device stays attached and no
	// other test runs.
	stuck bool
	// stopped holds the guests that stop has stopped.
	stopped map[*harness.Guest]bool
	// gpuLost is set when a guest with the iGPU had to be killed. Its
	// driver did not shut down, which leaves the iGPU unusable until the
	// host reboots, so no other test runs.
	gpuLost bool
}

func cmdTestGpu(args []string) error {
	root := harness.RepoRoot()
	fs := newFlags("test-gpu", `
usage: invirtio-test test-gpu [options]

Test the VDUSE virtio-gpu backend against the host's virtio_gpu. Each test
starts its own guest under the launcher and leaves no device behind. If a
process keeps a file of the device open, the run stops and leaves the
device attached, since removing virtio_gpu would break the host. Build the
guest with scripts/invirtio-build-guest.sh -t amdgpu. Without -device, the
guest has no GPU, and the device reports a DRM capset of zeros. With
-device, the guest drives the GPU, and the capset describes it. The host
must then not use the GPU, so stop the display manager first if the host
uses it. Every test checks that the guest's error counters stay at zero,
unless it sends commands that the device refuses, and that neither kernel
logs a warning. The guests' consoles go to <test>/guest-<n>.log in the
output directory. Run as root on the linux-host kernel.

Tests:`+gpuTestList())
	build := fs.String("guest", filepath.Join(root, "linux-uml/build-amdgpu"), "the build directory of the guest")
	out := fs.String("out", filepath.Join(root, "build/test-gpu"), "the output directory")
	device := fs.String("device", "", "the PCI address of the GPU to pass through, such as 0000:01:00.0 for the iGPU")
	rom := fs.String("rom", "", "with -device, the VBIOS image of a GPU without a ROM BAR, such as the iGPU")
	mesa := fs.String("mesa", filepath.Join(root, "build/mesa"), "the prefix of the Mesa that scripts/mesa-build.sh built")
	runRE := fs.String("run", "", "run only the tests whose names match this regular expression")
	vram := fs.Bool("vram", false, "with -device, place the mappable BOs that Mesa asks for in VRAM in CPU-visible VRAM, which the evict, pressure and bandwidth tests then use")
	fs.Parse(args)
	if fs.NArg() != 0 || (*device == "" && (*rom != "" || *vram)) {
		fs.Usage()
		os.Exit(2)
	}
	match, err := regexp.Compile(*runRE)
	if err != nil {
		return err
	}
	requireRoot()

	s := &gpuSuite{build: *build, mesa: *mesa, vram: *vram, stopped: map[*harness.Guest]bool{}}
	if *device != "" {
		// The guest writes VRAM through the GPU's BAR0, which native
		// amdgpu maps write-combined, and the host's mappings of VRAM BOs
		// take BAR0's memory type. The doorbells in BAR2 stay uncached.
		s.device = *device + ",wc_bars=0x1"
		if *rom != "" {
			r, err := filepath.Abs(*rom)
			if err != nil {
				return err
			}
			s.device += ",rom=" + r
		}
	}
	if s.out, err = filepath.Abs(*out); err != nil {
		return err
	}
	if err := s.setup(); err != nil {
		return err
	}
	defer os.RemoveAll(s.logDir)
	// A signal fails the test that runs, and no other test runs. A second
	// signal kills the guests and exits.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.ctx = ctx
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		<-sigs
		fmt.Println("stopping after a signal, a second one kills the guests")
		cancel()
		<-sigs
		// The test's files can still be open, and removing virtio_gpu then
		// breaks the host, so the device stays on the vDPA bus.
		s.mu.Lock()
		for _, g := range s.guests {
			g.Kill()
		}
		s.mu.Unlock()
		fmt.Printf("the device %s stays attached, remove it with vdpa dev del once no process uses it\n", gpuName)
		os.RemoveAll(s.logDir)
		harness.CloseOutput()
		os.Exit(1)
	}()

	mark := harness.KernelMark()
	for _, t := range gpuTests {
		if !match.MatchString(t.name) || ctx.Err() != nil {
			continue
		}
		fmt.Printf("== %s: %s\n", t.name, t.about)
		s.runTest(t)
		if s.gpuLost {
			return fmt.Errorf("a guest with the iGPU did not power off in order, so the iGPU is unusable until the host reboots, %d check(s) failed",
				len(s.Failures()))
		}
		if s.stuck {
			// The device stays attached, and the guests are no longer
			// needed. They power off in order, which keeps an iGPU usable.
			for _, g := range s.guests {
				s.stop(g)
			}
			lost := ""
			if s.gpuLost {
				lost = ", a guest with the iGPU did not power off in order, so the iGPU is unusable until the host reboots"
			}
			return fmt.Errorf("a file of %s is still open, so the device stays attached without its guest, remove it with vdpa dev del once no process uses it%s, %d check(s) failed",
				gpuName, lost, len(s.Failures()))
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("stopped by a signal, %d check(s) failed", len(s.Failures()))
	}
	warnings := harness.Warnings(harness.KernelLogSince(mark))
	for _, w := range warnings {
		fmt.Println("warning: " + w)
	}
	s.Check(len(warnings) == 0, "the host's kernel logs no warning")
	return s.Report()
}

func gpuTestList() string {
	var b strings.Builder
	for _, t := range gpuTests {
		fmt.Fprintf(&b, "\n  %-9s %s", t.name, t.about)
	}
	return b.String()
}

func (s *gpuSuite) setup() error {
	if harness.Run("sh", "-c", "command -v vdpa").Code != 0 {
		return fmt.Errorf("vdpa is not installed")
	}
	mods := []string{"vduse", "vdpa", "virtio_vdpa", "virtio_gpu"}
	if s.device != "" {
		mods = append(mods, "vfio-pci")
	}
	if err := harness.Modprobe(mods...); err != nil {
		return err
	}
	if err := os.MkdirAll(s.out, 0755); err != nil {
		return err
	}
	if err := harness.TeeOutput(filepath.Join(s.out, "test.log")); err != nil {
		return err
	}
	var err error
	s.logDir, err = harness.MakeLogDir(gpuName)
	return err
}

// runTest runs a test from a clean host, and afterwards removes what its
// guests left and checks their logs for kernel warnings.
func (s *gpuSuite) runTest(t gpuTest) {
	if !s.released() {
		return
	}
	harness.Cleanup(gpuName)
	os.Remove(filepath.Join(s.logDir, "inflight"))
	s.dir = filepath.Join(s.out, t.name)
	os.RemoveAll(s.dir)
	os.MkdirAll(s.dir, 0755)
	s.mu.Lock()
	s.guests = nil
	s.mu.Unlock()

	t.run(s)
	if s.stuck || !s.released() {
		return
	}

	harness.Detach(gpuName, s.ctx.Err() != nil)
	for _, g := range s.guests {
		s.stop(g)
	}
	harness.Cleanup(gpuName)
	var warnings []string
	for _, g := range s.guests {
		warnings = append(warnings, harness.Warnings(strings.Split(g.Log(), "\n"))...)
	}
	for _, w := range warnings {
		fmt.Println("warning: " + w)
	}
	s.Check(len(warnings) == 0, "%s: no guest logs a kernel warning", t.name)
}

// stop asks a guest to power off, and kills it if it does not, which leaves
// the iGPU of a guest with one unusable. Each guest is stopped once.
func (s *gpuSuite) stop(g *harness.Guest) {
	if s.stopped[g] {
		return
	}
	s.stopped[g] = true
	// The launcher kills a guest that has not powered off within its own
	// timeout, and exits with the guest's status, or 128 and the signal. A
	// guest that powered off exited with status 0 and logged its power-off,
	// whether it was stopped or exited by itself.
	if g.Running() {
		g.Signal(syscall.SIGTERM)
		g.Wait(40 * time.Second)
	}
	g.Kill()
	log := g.Log()
	clean := g.ExitCode() == 0 && strings.Contains(log, "reboot: Power down") &&
		!strings.Contains(log, "did not stop within")
	if !s.Check(clean, "the guest powers off in order") && s.device != "" {
		s.gpuLost = true
	}
}

// start starts a guest with 2G of memory under the launcher and waits until
// it has created the device and its shell answers.
func (s *gpuSuite) start() *harness.Guest {
	return s.startMem("2G")
}

// startMem starts a guest as start does, with mem as its memory size.
func (s *gpuSuite) startMem(mem string) *harness.Guest {
	return s.startGuest(mem, false)
}

// startGuest starts a guest as start does, with mem as its memory size, and
// with display, gives the device the guest's connectors as scanouts. The
// guest then runs without fbdev emulation, which would set modes of its own.
func (s *gpuSuite) startGuest(mem string, display bool) *harness.Guest {
	n := len(s.guests) + 1
	if s.ctx.Err() != nil {
		return nil
	}
	l := harness.Launch{
		Build:  s.build,
		Type:   "gpu",
		Name:   gpuName,
		LogDir: s.logDir,
		Args:   []string{"mem=" + mem, "init_shell"},
	}
	var opts []string
	if s.vram {
		opts = append(opts, "vram")
	}
	if display {
		opts = append(opts, "display")
		l.Args = append(l.Args, "drm_kms_helper.fbdev_emulation=0")
	}
	l.Options = strings.Join(opts, ",")
	if s.device != "" {
		l.Devices = []string{s.device}
	}
	g, err := harness.LaunchGuest(filepath.Join(s.dir, fmt.Sprintf("guest-%d.log", n)), l)
	if !s.Check(err == nil, "guest %d starts%s", n, errSuffix(err)) {
		return nil
	}
	s.mu.Lock()
	s.guests = append(s.guests, g)
	s.mu.Unlock()
	ok := g.WaitFor(gpuName+": created gpu device", 2*time.Minute) &&
		strings.Contains(g.Output("echo ready", time.Minute), "ready")
	if !s.Check(ok && g.Running(), "guest %d creates the device and starts its shell", n) {
		return nil
	}
	return g
}

// attach adds the device to the vDPA bus and returns the host's render
// node for it.
func (s *gpuSuite) attach() string {
	// The backing of 2D resources stays in the bounce region for the
	// resources' lifetimes, and virtio_gpu lets it take half of the region.
	// The size can only be set before the first attach of the device.
	bounce := filepath.Join("/sys/class/vduse", gpuName, "bounce_size")
	werr := harness.Write(bounce, strconv.Itoa(gpuBounceSize))
	size := harness.Read(bounce)
	if !s.Check(size == strconv.Itoa(gpuBounceSize),
		"the device's bounce region is %d bytes, %s read back%s", gpuBounceSize, size, errSuffix(werr)) {
		return ""
	}
	err := harness.Attach(gpuName)
	if !s.Check(err == nil, "vdpa dev add attaches the device%s", errSuffix(err)) {
		return ""
	}
	// virtio_gpu registers its DRM device on the virtio device's parent.
	pattern := filepath.Join("/sys/bus/vdpa/devices", gpuName, "drm/renderD*")
	var node string
	ok := harness.Wait(func() bool {
		nodes := harness.Glob(pattern)
		if len(nodes) == 0 {
			return false
		}
		node = "/dev/dri/" + filepath.Base(nodes[0])
		return harness.Exists(node)
	}, 30*time.Second, 200*time.Millisecond)
	if !s.Check(ok, "virtio_gpu registers a render node") {
		return ""
	}
	return node
}

// gpuDRMDir is the sysfs directory of the DRM nodes of the test's device.
var gpuDRMDir = filepath.Join("/sys/bus/vdpa/devices", gpuName, "drm")

// drmHolders returns the processes that hold one of the DRM nodes in a
// device's sysfs drm directory open, found by the nodes' device numbers.
func drmHolders(dir string) []string {
	nodes := map[uint64]bool{}
	for _, n := range harness.Glob(filepath.Join(dir, "*")) {
		var major, minor uint32
		dev := harness.Read(filepath.Join(dir, n, "dev"))
		if _, err := fmt.Sscanf(dev, "%d:%d", &major, &minor); err == nil {
			nodes[unix.Mkdev(major, minor)] = true
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	var pids []string
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	for _, fd := range fds {
		var st unix.Stat_t
		if unix.Stat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || !nodes[st.Rdev] {
			continue
		}
		pid := strings.Split(fd, "/")[2]
		if len(pids) == 0 || pids[len(pids)-1] != pid {
			pids = append(pids, pid)
		}
	}
	return pids
}

// released waits until no process holds the device's DRM nodes, which a
// desktop can open when the device appears. If one keeps them open, the run
// is stuck, since removing virtio_gpu then breaks the host.
func (s *gpuSuite) released() bool {
	var pids []string
	ok := harness.Wait(func() bool {
		pids = drmHolders(gpuDRMDir)
		return len(pids) == 0
	}, 30*time.Second, 200*time.Millisecond)
	if !ok {
		s.Check(false, "no process holds the device's DRM nodes%s", listSuffix("held by", pids))
		s.stuck = true
	}
	return ok
}

// virtioDev returns the device's virtio device on the virtio bus.
func (s *gpuSuite) virtioDev() string {
	devs := harness.Glob(filepath.Join("/sys/bus/vdpa/devices", gpuName, "virtio*"))
	if len(devs) == 0 {
		return ""
	}
	return devs[0]
}

// counters checks that the guest's error counters are at zero.
func (s *gpuSuite) counters(g *harness.Guest) {
	c := g.Counters()
	if !s.Check(len(c) > 0, "the guest reports its counters") {
		return
	}
	for _, name := range gpuGuestCounters {
		v, ok := c[name]
		if s.Check(ok, "the guest reports its %s", name) {
			s.Check(v == 0, "the guest's %s stays at zero, not %d", name, v)
		}
	}
}

// contexts returns the guest's number of contexts, or -1 if it does not
// report it.
func (s *gpuSuite) contexts(g *harness.Guest) int64 {
	if v, ok := g.Counters()["contexts"]; ok {
		return v
	}
	return -1
}

// ioctl runs an ioctl whose argument holds the addresses of the objects in
// pinned, which stay in place until it returns.
func ioctl(fd int, req uintptr, arg unsafe.Pointer, pinned ...any) error {
	var p runtime.Pinner
	defer p.Unpin()
	for _, o := range pinned {
		p.Pin(o)
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

func openRender(node string) (int, error) {
	return unix.Open(node, unix.O_RDWR|unix.O_CLOEXEC, 0)
}

func getparam(fd int, param uint64) (uint64, error) {
	value := new(uint64)
	arg := struct{ param, value uint64 }{param, uint64(uintptr(unsafe.Pointer(value)))}
	err := ioctl(fd, virtgpuGetparam, unsafe.Pointer(&arg), value)
	return *value, err
}

func getCaps(fd int, id uint32, size uint32) ([]byte, error) {
	buf := make([]byte, size)
	arg := struct {
		id, version uint32
		addr        uint64
		size, pad   uint32
	}{id, 0, uint64(uintptr(unsafe.Pointer(&buf[0]))), size, 0}
	err := ioctl(fd, virtgpuGetCaps, unsafe.Pointer(&arg), &buf[0])
	return buf, err
}

// contextInit creates the file's context with a capset and Mesa's number
// of rings.
func contextInit(fd int, capset uint64) error {
	params := &[2]struct{ param, value uint64 }{
		{virtgpuContextCapsetID, capset}, {virtgpuContextNumRings, 64},
	}
	arg := struct {
		num, pad uint32
		params   uint64
	}{2, 0, uint64(uintptr(unsafe.Pointer(&params[0])))}
	return ioctl(fd, virtgpuContextInit, unsafe.Pointer(&arg), params)
}

func gpuTestProbe(s *gpuSuite) {
	mark := harness.KernelMark()
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	log := strings.Join(harness.KernelLogSince(mark), "\n")
	for _, line := range []string{
		"features: +virgl -edid +resource_blob +host_visible",
		"features: +context_init -blob_alignment",
		"KMS disabled",
		"number of cap sets: 1",
		fmt.Sprintf("cap set 0: id %d, max-version 0, max-size %d", gpuCapsetDRM, gpuCapsetSize),
	} {
		s.Check(strings.Contains(log, line), "virtio_gpu logs %q", line)
	}

	fd, err := openRender(node)
	if !s.Check(err == nil, "the render node opens%s", errSuffix(err)) {
		return
	}
	defer unix.Close(fd)
	for _, p := range []struct {
		name        string
		param, want uint64
	}{
		{"3D_FEATURES", virtgpuParam3D, 1},
		{"RESOURCE_BLOB", virtgpuParamResourceBlob, 1},
		{"HOST_VISIBLE", virtgpuParamHostVisible, 1},
		{"CONTEXT_INIT", virtgpuParamContextInit, 1},
		{"SUPPORTED_CAPSET_IDs", virtgpuParamCapsetIDs, 1 << gpuCapsetDRM},
	} {
		v, err := getparam(fd, p.param)
		s.Check(err == nil && v == p.want, "VIRTGPU_PARAM_%s is %d, not %d%s", p.name, p.want, v, errSuffix(err))
	}

	caps, err := getCaps(fd, gpuCapsetDRM, gpuCapsetSize)
	if !s.Check(err == nil, "the DRM capset is read%s", errSuffix(err)) {
		return
	}
	le := binary.LittleEndian
	if s.device == "" {
		s.Check(bytes.Count(caps, []byte{0}) == len(caps), "without a GPU, the capset is zeros")
	} else {
		name, _, _ := bytes.Cut(caps[464:], []byte{0})
		s.Check(le.Uint32(caps[16:]) == gpuContextAmdgpu, "the capset's context type is amdgpu, not %d", le.Uint32(caps[16:]))
		s.Check(le.Uint32(caps[4:]) == 3, "the capset's DRM version is 3, not %d", le.Uint32(caps[4:]))
		s.Check(len(name) > 0, "the capset names the GPU %q", name)
		fmt.Printf("capset: DRM %d.%d.%d, address32_hi 0x%x, family %d, asic 0x%x, %q\n",
			le.Uint32(caps[4:]), le.Uint32(caps[8:]), le.Uint32(caps[12:]),
			le.Uint32(caps[24:]), le.Uint32(caps[24+24+12:]), le.Uint32(caps[24+24:]), name)
	}
	s.counters(g)
}

func gpuTestContexts(s *gpuSuite) {
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	var fds []int
	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	for i := 0; i < 2; i++ {
		fd, err := openRender(node)
		if !s.Check(err == nil, "the render node opens%s", errSuffix(err)) {
			return
		}
		fds = append(fds, fd)
		err = contextInit(fd, gpuCapsetDRM)
		s.Check(err == nil, "process %d creates a DRM context%s", i+1, errSuffix(err))
	}
	ok := harness.Wait(func() bool { return g.Counters()["contexts"] == 2 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest has 2 contexts")
	s.counters(g)

	unix.Close(fds[0])
	fds = fds[1:]
	ok = harness.Wait(func() bool { return g.Counters()["contexts"] == 1 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "closing one file destroys its context in the guest")

	unix.Close(fds[0])
	fds = nil
	ok = harness.Wait(func() bool { return s.contexts(g) == 0 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "closing the other file destroys its context in the guest")

	// Removing virtio_gpu while a file is open breaks the host, so the
	// device is reset with no context left.
	before, ok := g.Counters()["resets"]
	if !s.Check(ok, "the guest reports its resets") {
		return
	}
	if !s.released() {
		return
	}
	dev := s.virtioDev()
	err := harness.Write("/sys/bus/virtio/drivers/virtio_gpu/unbind", filepath.Base(dev))
	if !s.Check(err == nil, "virtio_gpu unbinds from the device%s", errSuffix(err)) {
		return
	}
	ok = harness.Wait(func() bool { return g.Counters()["resets"] > before }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "unbinding resets the device in the guest")
	err = harness.Write("/sys/bus/virtio/drivers/virtio_gpu/bind", filepath.Base(dev))
	if !s.Check(err == nil, "virtio_gpu binds to the device again%s", errSuffix(err)) {
		return
	}
	node = ""
	ok = harness.Wait(func() bool {
		nodes := harness.Glob(filepath.Join("/sys/bus/vdpa/devices", gpuName, "drm/renderD*"))
		if len(nodes) > 0 {
			node = "/dev/dri/" + filepath.Base(nodes[0])
		}
		return node != "" && harness.Exists(node)
	}, 30*time.Second, 200*time.Millisecond)
	if !s.Check(ok, "virtio_gpu registers a render node again") {
		return
	}
	fd, err := openRender(node)
	if !s.Check(err == nil, "the new render node opens%s", errSuffix(err)) {
		return
	}
	err = contextInit(fd, gpuCapsetDRM)
	s.Check(err == nil, "a process creates a DRM context after the reset%s", errSuffix(err))
	ok = harness.Wait(func() bool { return g.Counters()["contexts"] == 1 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest has the new context")
	unix.Close(fd)
	ok = harness.Wait(func() bool { return s.contexts(g) == 0 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "closing the file destroys its context in the guest")
	s.counters(g)
}

func gpuTestVirgl(s *gpuSuite) {
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	fd, err := openRender(node)
	if !s.Check(err == nil, "the render node opens%s", errSuffix(err)) {
		return
	}
	// A 3D resource makes virtio_gpu create a virgl context for the file.
	rc := struct {
		target, format, bind, width, height, depth, arraySize, lastLevel uint32
		nrSamples, flags, boHandle, resHandle, size, stride              uint32
	}{target: 2, format: 1, width: 64, height: 64, depth: 1, arraySize: 1}
	done := make(chan error, 1)
	go func() { done <- ioctl(fd, virtgpuResourceCreate, unsafe.Pointer(&rc)) }()
	select {
	case <-done:
		s.Check(true, "creating a virgl resource returns")
	case <-time.After(30 * time.Second):
		s.Check(false, "creating a virgl resource returns")
		s.stuck = true
		return
	}
	unix.Close(fd)

	ok := harness.Wait(func() bool { return g.Counters()["invalid_commands"] > 0 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the device refuses the virgl commands")

	fd, err = openRender(node)
	if !s.Check(err == nil, "the render node opens%s", errSuffix(err)) {
		return
	}
	defer unix.Close(fd)
	err = contextInit(fd, gpuCapsetDRM)
	s.Check(err == nil, "a process creates a DRM context afterwards%s", errSuffix(err))
	ok = harness.Wait(func() bool { return g.Counters()["contexts"] == 1 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest has the new context")
}

// createShmem creates the context's shared memory buffer, blob 0, and
// returns its GEM handle.
func createShmem(fd int) (uint32, error) {
	arg := struct {
		blobMem, blobFlags, boHandle, resHandle uint32
		size                                    uint64
		pad, cmdSize                            uint32
		cmd, blobID                             uint64
	}{blobMem: virtgpuBlobMemHost3D, blobFlags: virtgpuBlobFlagMappable, size: gpuShmemSize}
	err := ioctl(fd, virtgpuResourceCreateBlob, unsafe.Pointer(&arg))
	return arg.boHandle, err
}

// mapOffset returns the fake offset at which a GEM object is mapped.
func mapOffset(fd int, handle uint32) (int64, error) {
	arg := struct {
		offset      uint64
		handle, pad uint32
	}{handle: handle}
	err := ioctl(fd, virtgpuMap, unsafe.Pointer(&arg))
	return int64(arg.offset), err
}

func primeHandleToFD(fd int, handle uint32) (int, error) {
	arg := struct {
		handle, flags uint32
		fd            int32
	}{handle: handle, flags: unix.O_CLOEXEC | unix.O_RDWR}
	err := ioctl(fd, drmPrimeHandleToFD, unsafe.Pointer(&arg))
	return int(arg.fd), err
}

// readFaults reads the first word of a mapping and reports whether the read
// faulted.
func readFaults(b []byte) (faulted bool) {
	done := make(chan bool)
	go func() {
		debug.SetPanicOnFault(true)
		defer func() { done <- recover() != nil }()
		// An atomic load always reads the page, which a plain load whose
		// value is unused need not.
		atomic.LoadUint32((*uint32)(unsafe.Pointer(&b[0])))
	}()
	return <-done
}

// registerBuffer registers a mapping as an io_uring buffer and returns the
// error, or nil if io_uring is not available.
func registerBuffer(b []byte) (error, bool) {
	var params [ioringParamsSize]byte
	ring, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0)
	if errno != 0 {
		return nil, false
	}
	defer unix.Close(int(ring))
	iov := unix.Iovec{Base: &b[0]}
	iov.SetLen(len(b))
	_, _, errno = unix.Syscall6(unix.SYS_IO_URING_REGISTER, ring, ioringRegisterBuffers,
		uintptr(unsafe.Pointer(&iov)), 1, 0, 0)
	if errno != 0 {
		return errno, true
	}
	return nil, true
}

func gpuTestMap(s *gpuSuite) {
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	// The files and mappings are released before the guest's device is
	// removed, and the deferred release skips those already gone.
	var drm, dmabuf []byte
	fd, buf := -1, -1
	defer func() {
		for _, m := range [][]byte{drm, dmabuf} {
			if m != nil {
				unix.Munmap(m)
			}
		}
		for _, f := range []int{buf, fd} {
			if f >= 0 {
				unix.Close(f)
			}
		}
	}()
	fd, err := openRender(node)
	if !s.Check(err == nil, "the render node opens%s", errSuffix(err)) {
		return
	}
	err = contextInit(fd, gpuCapsetDRM)
	if !s.Check(err == nil, "a process creates a DRM context%s", errSuffix(err)) {
		return
	}
	handle, err := createShmem(fd)
	if !s.Check(err == nil, "the process creates its shared memory buffer%s", errSuffix(err)) {
		return
	}
	offset, err := mapOffset(fd, handle)
	if !s.Check(err == nil, "the buffer gets a mapping offset%s", errSuffix(err)) {
		return
	}

	private, err := unix.Mmap(fd, offset, gpuShmemSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
	if err == nil {
		unix.Munmap(private)
	}
	s.Check(err == unix.EINVAL, "a private mapping of the buffer is refused%s", errSuffix(err))

	drm, err = unix.Mmap(fd, offset, gpuShmemSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if !s.Check(err == nil, "the buffer maps through the DRM fd%s", errSuffix(err)) {
		return
	}
	le := binary.LittleEndian
	s.Check(le.Uint32(drm[4:]) == gpuShmemRspOffset, "the guest's header gives the responses' offset %d, not %d",
		gpuShmemRspOffset, le.Uint32(drm[4:]))
	drm[gpuShmemSize-1] = 0x5a

	buf, err = primeHandleToFD(fd, handle)
	if !s.Check(err == nil, "the buffer is exported as a dma-buf%s", errSuffix(err)) {
		buf = -1
		return
	}
	dmabuf, err = unix.Mmap(buf, 0, gpuShmemSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if !s.Check(err == nil, "the dma-buf maps%s", errSuffix(err)) {
		return
	}
	s.Check(le.Uint32(dmabuf[4:]) == gpuShmemRspOffset && dmabuf[gpuShmemSize-1] == 0x5a,
		"the dma-buf mapping shows the guest's header and the host's write")

	if err, ok := registerBuffer(drm); ok {
		s.Check(err == unix.EFAULT, "registering the mapping as an io_uring buffer fails with EFAULT%s", errSuffix(err))
	} else {
		fmt.Println("io_uring is not available, so its check is skipped")
	}
	ok := harness.Wait(func() bool { return g.Counters()["resources"] == 1 }, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest has the buffer's resource")
	s.counters(g)

	// The guest's exit closes its VDUSE fd, which revokes the region. The
	// guest powers off in order, since an iGPU whose driver did not shut
	// down stays unusable for the next guest.
	s.stop(g)
	ok = harness.Wait(func() bool { return readFaults(drm) && readFaults(dmabuf) }, 30*time.Second, 200*time.Millisecond)
	s.Check(ok, "after the guest exits, both mappings give SIGBUS")

	unix.Munmap(drm)
	unix.Munmap(dmabuf)
	drm, dmabuf = nil, nil
	unix.Close(buf)
	unix.Close(fd)
	buf, fd = -1, -1
	if !s.released() {
		return
	}
	err = harness.Detach(gpuName, true)
	s.Check(err == nil, "vdpa dev del removes the device of the dead guest%s", errSuffix(err))
}

// mesaIsolation is a shell script, for unshare --mount, that replaces
// /dev/dri with a directory of the nodes in GPU_NODES, each given as
// name=major:minor, and then runs its arguments. With GPU_USER, given as
// uid:gid, the nodes belong to that user, and the arguments run as that
// user without supplementary groups.
const mesaIsolation = `mount -t tmpfs -o mode=0755 none /dev/dri || exit 125
for e in $GPU_NODES; do
	n=${e%%=*} d=${e#*=}
	mknod -m 0600 "/dev/dri/$n" c "${d%:*}" "${d#*:}" || exit 125
	[ -z "$GPU_USER" ] || chown "$GPU_USER" "/dev/dri/$n" || exit 125
done
[ -z "$GPU_USER" ] || exec setpriv --reuid="${GPU_USER%:*}" --regid="${GPU_USER#*:}" --clear-groups -- "$@"
exec "$@"`

// mesaCommand returns a command that runs a program with the Mesa prefix
// and only the test device's DRM nodes, as isolatedMesaCommand does.
func (s *gpuSuite) mesaCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return isolatedMesaCommand(ctx, s.mesa, gpuDRMDir, name, args...)
}

// isolatedMesaCommand returns a command that runs a program with a Mesa
// prefix in a mount namespace whose /dev/dri holds only the DRM nodes in a
// device's sysfs drm directory. RADV and EGL would otherwise pick another
// GPU, if the host has one. The program replaces the shell, so it keeps the
// command's process and exit status.
func isolatedMesaCommand(ctx context.Context, prefix, dir, name string, args ...string) *exec.Cmd {
	argv := append([]string{"--mount", "sh", "-c", mesaIsolation, "sh", name}, args...)
	cmd := exec.CommandContext(ctx, "unshare", argv...)
	cmd.Env = append(mesaEnviron(prefix), "GPU_NODES="+gpuNodes(dir))
	return cmd
}

// gpuNodes returns the DRM nodes in a device's sysfs drm directory, as
// name=major:minor separated by spaces.
func gpuNodes(dir string) string {
	var nodes []string
	for _, pattern := range []string{"card*", "renderD*"} {
		for _, n := range harness.Glob(filepath.Join(dir, pattern)) {
			if dev := harness.Read(filepath.Join(dir, n, "dev")); dev != "" {
				nodes = append(nodes, n+"="+dev)
			}
		}
	}
	return strings.Join(nodes, " ")
}

// mesaEnviron returns an environment that uses a Mesa prefix, as
// scripts/mesa-env.sh sets up.
func mesaEnviron(prefix string) []string {
	return append(os.Environ(),
		"LD_LIBRARY_PATH="+filepath.Join(prefix, "lib"),
		"VK_DRIVER_FILES="+filepath.Join(prefix, "share/vulkan/icd.d/radeon_icd.x86_64.json"),
		"__EGL_VENDOR_LIBRARY_FILENAMES="+filepath.Join(prefix, "share/glvnd/egl_vendor.d/50_mesa.json"),
		"GBM_BACKENDS_PATH="+filepath.Join(prefix, "lib/gbm"))
}

// gpuTestMesa checks that libdrm reports the render node, whose parent is a
// vDPA device, so that RADV considers it. Without a GPU the capset is
// zeros, and RADV stops there.
func gpuTestMesa(s *gpuSuite) {
	if !harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")) {
		s.Check(false, "the Mesa prefix %s is built", s.mesa)
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	cmd := s.mesaCommand(s.ctx, "vulkaninfo", "--summary")
	cmd.Env = append(cmd.Env, "RADV_DEBUG=startup")
	// Vulkaninfo fails without a GPU behind the capset, so only its
	// output counts.
	out, err := cmd.CombinedOutput()
	os.WriteFile(filepath.Join(s.dir, "vulkaninfo.log"), out, 0644)
	if len(out) == 0 && !s.Check(err == nil, "vulkaninfo runs%s", errSuffix(err)) {
		return
	}
	s.Check(strings.Contains(string(out), "radv: info: Found device '"+node+"'"),
		"RADV finds %s, see vulkaninfo.log", node)
	s.counters(g)
}

// runMesa runs a program with the Mesa prefix and saves its output in the
// test's directory.
func (s *gpuSuite) runMesa(log string, name string, args ...string) string {
	return s.runMesaFor(2*time.Minute, log, name, args...)
}

// runMesaFor runs a program as runMesa does, for at most timeout.
func (s *gpuSuite) runMesaFor(timeout time.Duration, log string, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	cmd := s.mesaCommand(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	os.WriteFile(filepath.Join(s.dir, log), out, 0644)
	s.Check(err == nil, "%s runs%s, see %s", name, errSuffix(err), log)
	return string(out)
}

// commands returns the number of commands that the guest's device has
// served, or -1 if the guest does not report it.
func (s *gpuSuite) commands(g *harness.Guest) int64 {
	if v, ok := g.Counters()["commands"]; ok {
		return v
	}
	return -1
}

// gpuTestNative checks that the host's Mesa drives the guest's iGPU through
// native context, which needs a guest with the iGPU.
func gpuTestNative(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the native test needs -device, so it is skipped")
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	if s.attach() == "" {
		return
	}

	// A GPU that the host drives itself would pass the checks of the output
	// too, so the guest must also have served the programs' commands.
	before := s.commands(g)
	out := s.runMesa("vulkaninfo.log", "vulkaninfo", "--summary")
	s.Check(strings.Contains(out, "DRIVER_ID_MESA_RADV") && strings.Contains(out, "AMD"),
		"vulkaninfo lists the Radeon through RADV, see vulkaninfo.log")
	after := s.commands(g)
	s.Check(before >= 0 && after > before, "the guest serves vulkaninfo's commands")
	out = s.runMesa("eglinfo.log", "eglinfo", "-B", "-p", "surfaceless")
	s.Check(strings.Contains(out, "radeonsi"), "eglinfo reports radeonsi, see eglinfo.log")
	s.Check(after >= 0 && s.commands(g) > after, "the guest serves eglinfo's commands")
	s.counters(g)
}

var (
	vkmarkSceneRE = regexp.MustCompile(`(?m)^\[(.+)\] (.*): FPS: (\d+) FrameTime: ([0-9.]+) ms$`)
	vkmarkScoreRE = regexp.MustCompile(`(?m)^\s*vkmark Score: (\d+)\s*$`)
)

// gpuTestRender runs vkmark's default scenes headless on the guest's iGPU,
// which submits command buffers, waits on fences and maps buffers.
func gpuTestRender(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the render test needs -device, so it is skipped")
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	if s.attach() == "" {
		return
	}

	before := s.commands(g)
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	cmd := s.mesaCommand(ctx, "vkmark", "--winsys", "headless")
	out, err := cmd.CombinedOutput()
	os.WriteFile(filepath.Join(s.dir, "vkmark.log"), out, 0644)
	log := string(out)
	s.Check(err == nil, "vkmark finishes%s, see vkmark.log", errSuffix(err))
	s.Check(strings.Contains(log, "RADV"), "vkmark uses RADV")
	s.Check(!strings.Contains(log, "DEVICE_LOST"), "the device is never lost")

	for _, m := range vkmarkSceneRE.FindAllStringSubmatch(log, -1) {
		fmt.Printf("vkmark: %-10s %s: %s FPS, %s ms\n", m[1], m[2], m[3], m[4])
	}
	m := vkmarkScoreRE.FindStringSubmatch(log)
	score := 0
	if m != nil {
		score, _ = strconv.Atoi(m[1])
	}
	s.Check(score > 0, "vkmark reports a score, %d", score)
	// Each frame is at least one submission, so a GPU that the host drives
	// itself would leave the guest's count nearly unchanged.
	served := s.commands(g) - before
	s.Check(before >= 0 && served > 1000, "the guest serves vkmark's commands, %d", served)
	s.counters(g)
}

// gpuTestShare runs testprogs/vk-dmabuf-share, in which one process fills a
// buffer on the GPU and exports it as a dma-buf, and another, with its own
// DRM file and so its own context in the guest, imports it and copies it on
// the GPU. The guest attaches the buffer's resource to the second context.
func gpuTestShare(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the share test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/vk-dmabuf-share")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}

	before := s.commands(g)
	// Both processes take the Vulkan device of the guest's render node, not
	// a GPU that the host drives itself.
	out := s.runMesa("share.log", prog, node)
	s.Check(strings.Contains(out, "importer: the buffer holds the exporter's pattern"),
		"the importer reads the exporter's pattern, see share.log")
	s.Check(before >= 0 && s.commands(g) > before, "the guest serves both processes' commands")
	ok := harness.Wait(func() bool {
		v, ok := g.Counters()["resources"]
		return ok && v == 0
	}, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest frees the shared buffer's resource once both processes exit")
	s.counters(g)
}

// gpuTestEvict runs testprogs/vk-evict, whose host-visible buffer the guest
// evicts from GTT, or with -vram from VRAM, before each of its rounds. An
// eviction unmaps the buffer from the region, and the program's next access
// faults and maps it again.
func gpuTestEvict(s *gpuSuite) {
	const rounds = 2
	if s.device == "" {
		fmt.Println("the evict test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/vk-evict")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	log, err := os.Create(filepath.Join(s.dir, "evict.log"))
	if !s.Check(err == nil, "the test creates evict.log%s", errSuffix(err)) {
		return
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	args := []string{node}
	if s.vram {
		args = append(args, "vram")
	}
	cmd := s.mesaCommand(ctx, prog, args...)
	cmd.Stderr = log
	stdin, err := cmd.StdinPipe()
	var stdout io.ReadCloser
	if err == nil {
		stdout, err = cmd.StdoutPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if !s.Check(err == nil, "%s starts%s", prog, errSuffix(err)) {
		return
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			fmt.Fprintln(log, sc.Text())
			lines <- sc.Text()
		}
	}()
	s.evictRounds(ctx, g, rounds, stdin, lines)
	// The program exits at the end of its input, and its output is read to
	// the end before it is waited for.
	stdin.Close()
	for range lines {
	}
	err = cmd.Wait()
	s.Check(err == nil, "%s exits%s, see evict.log", prog, errSuffix(err))

	c := g.Counters()
	s.Check(c["faults_refused"] == 0, "the guest refuses no fault, not %d", c["faults_refused"])
	ok := harness.Wait(func() bool {
		v, ok := g.Counters()["resources"]
		return ok && v == 0
	}, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest frees the buffer's resource once the program exits")
	s.counters(g)
}

// evictRounds evicts the guest's GTT or VRAM before each round of vk-evict,
// and checks that the eviction unmaps the program's buffer and that the
// round maps it again through faults.
func (s *gpuSuite) evictRounds(ctx context.Context, g *harness.Guest, rounds int,
	stdin io.Writer, lines <-chan string) {
	// next waits for the program's next line that holds text, and reports
	// whether it printed one.
	next := func(text string) bool {
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					return false
				}
				if strings.Contains(line, text) {
					return true
				}
			case <-ctx.Done():
				return false
			}
		}
	}
	for round := 0; round < rounds; round++ {
		if !s.Check(next(fmt.Sprintf("round %d ready", round)),
			"vk-evict starts round %d, see evict.log", round) {
			return
		}
		before := g.Counters()
		out := g.Output("cat /sys/kernel/debug/dri/*/amdgpu_evict_"+s.memory(), 30*time.Second)
		fields := strings.Fields(out)
		s.Check(len(fields) > 0 && strings.Trim(strings.Join(fields, ""), "0") == "",
			"the guest evicts its %s, %q", s.memory(), strings.TrimSpace(out))
		evicted := g.Counters()
		s.Check(evicted["moves"] > before["moves"],
			"the eviction unmaps the buffer, %d moves", evicted["moves"]-before["moves"])

		if _, err := io.WriteString(stdin, "\n"); !s.Check(err == nil,
			"the test starts round %d%s", round, errSuffix(err)) {
			return
		}
		if !s.Check(next(fmt.Sprintf("round %d: the buffer holds its patterns", round+1)),
			"round %d keeps the buffer's contents, see evict.log", round) {
			return
		}
		after := g.Counters()
		s.Check(after["faults"] > evicted["faults"] &&
			after["msg_shm_fault"] > evicted["msg_shm_fault"],
			"the round's accesses map the buffer again through faults, %d faults",
			after["faults"]-evicted["faults"])
	}
}

// gpuTestPressure runs testprogs/vk-pressure in a guest with 1G of memory,
// whose GTT and TTM page limit are half of it. The program's buffers exceed
// both, or with -vram, the CPU-visible VRAM, so the guest's TTM evicts and
// swaps out buffers that the host maps, and the host's accesses map them
// again through faults.
func gpuTestPressure(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the pressure test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/vk-pressure")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.startMem("1G")
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}

	// RADV reports part of GTT as device-local memory on an APU, so the
	// guest's own size of the memory sets how much the program allocates.
	file := "mem_info_gtt_total"
	if s.vram {
		file = "mem_info_vis_vram_total"
	}
	total := strings.Fields(g.Output("cat /sys/class/drm/card*/device/"+file, 10*time.Second))
	size := int64(0)
	if len(total) > 0 {
		size, _ = strconv.ParseInt(total[0], 10, 64)
	}
	if !s.Check(size > 0, "the guest reports the size of its %s, %d MiB", s.memory(), size>>20) {
		return
	}
	// The buffers beyond visible VRAM are evicted to the guest's 1G of
	// memory, which holds them only while visible VRAM is small.
	if s.vram && size > 512<<20 {
		fmt.Printf("visible VRAM of %d MiB is too large for the pressure test, so it is skipped\n", size>>20)
		return
	}

	args := []string{node, strconv.FormatInt(size, 10)}
	if s.vram {
		args = append(args, "vram")
	}
	before := g.Counters()
	// The host maps VRAM uncached, which makes the program's passes slow.
	out := s.runMesaFor(10*time.Minute, "pressure.log", prog, args...)
	s.Check(strings.Contains(out, "the GPU's fill and the last pattern are in buffer 0"),
		"every buffer keeps its contents, see pressure.log")
	after := g.Counters()
	moves := after["moves"] - before["moves"]
	faults := after["faults"] - before["faults"]
	s.Check(moves > 0 && faults > 0,
		"the guest unmaps buffers that move and maps them again through faults, %d moves and %d faults",
		moves, faults)
	s.Check(after["faults_refused"] == 0, "the guest refuses no fault, not %d", after["faults_refused"])
	ok := harness.Wait(func() bool {
		v, ok := g.Counters()["resources"]
		return ok && v == 0
	}, 10*time.Second, 200*time.Millisecond)
	s.Check(ok, "the guest frees the buffers' resources once the program exits")
	s.counters(g)
}

// memory returns the memory that the evict and pressure tests use, as
// amdgpu's debugfs names it.
func (s *gpuSuite) memory() string {
	if s.vram {
		return "vram"
	}
	return "gtt"
}

var bandwidthRE = regexp.MustCompile(`(?m)^vk-bandwidth: main: (\w+ \w+) (\d+) MiB/s$`)

// gpuTestBandwidth runs testprogs/vk-bandwidth on the memory that the evict
// and pressure tests use, and prints how fast the CPU writes, reads and
// copies into it. It checks only that the program measures all three.
func gpuTestBandwidth(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the bandwidth test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/vk-bandwidth")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.start()
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}

	args := []string{node}
	if s.vram {
		args = append(args, "vram")
	}
	// Uncached reads of VRAM are slow.
	out := s.runMesaFor(10*time.Minute, "bandwidth.log", prog, args...)
	m := bandwidthRE.FindAllStringSubmatch(out, -1)
	for _, r := range m {
		fmt.Printf("bandwidth: %s %s MiB/s\n", r[1], r[2])
	}
	s.Check(len(m) == 3, "vk-bandwidth measures writes, reads and copies, see bandwidth.log")
	s.counters(g)
}

var (
	kmsModeRE = regexp.MustCompile(`(?m)^kms-flip: connector \d+, (\d+)x(\d+)@(\d+)$`)
	kmsRateRE = regexp.MustCompile(`(?m)^kms-flip: (\d+) flips in ([0-9.]+) s, ([0-9.]+) Hz$`)
)

// gpuTestDisplay runs testprogs/kms-flip on the host's DRM card of the
// device, in a guest that gives the device its connectors as scanouts. The
// program flips frames that radeonsi renders through native context, and
// the guest shows each on its connector. The host's flush of each frame
// waits for the flip, so the flips come at the mode's refresh rate, paced by
// the flips and not by the host's vblank timer. A GBM cursor moves on each
// frame, which the guest shows on the CRTC's cursor plane.
func gpuTestDisplay(s *gpuSuite) {
	const frames = 301
	if s.device == "" {
		fmt.Println("the display test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/kms-flip")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	card := s.card(node)
	if card == "" {
		return
	}

	if !s.console(g) {
		return
	}
	before := s.commands(g)
	start := g.Counters()
	out := s.runMesa("kms-flip.log", prog, card, strconv.Itoa(frames), "cursor")
	mode := kmsModeRE.FindStringSubmatch(out)
	rate := kmsRateRE.FindStringSubmatch(out)
	if !s.Check(mode != nil && rate != nil, "kms-flip flips %d frames, see kms-flip.log", frames-1) {
		s.blocked(g, "blocked.log")
		return
	}
	refresh, _ := strconv.ParseFloat(mode[3], 64)
	hz, _ := strconv.ParseFloat(rate[3], 64)
	fmt.Printf("display: %sx%s@%s, %s Hz\n", mode[1], mode[2], mode[3], rate[3])
	s.Check(refresh > 0 && hz > refresh*0.9 && hz < refresh*1.1,
		"the flips come at the mode's refresh rate, %.1f Hz for %.0f Hz", hz, refresh)
	s.Check(before >= 0 && s.commands(g) > before, "the guest serves the program's commands")
	c := g.Counters()
	if n := c["flips_timed"]; n > 0 {
		fmt.Printf("display: in the guest, a flip's commit takes %d us and its flip comes %d us after its command\n",
			c["flip_commit_us"]/n, c["flip_wait_us"]/n)
	}
	flipped := c["flips"] - start["flips"]
	s.Check(flipped >= frames-1, "the host's flushes wait for the guest's flips, %d of %d", flipped, frames-1)
	updates := c["cursor_updates"] - start["cursor_updates"]
	moves := c["cursor_moves"] - start["cursor_moves"]
	s.Check(updates >= 1 && moves >= frames-1,
		"the guest shows the cursor and moves it, %d updates and %d moves", updates, moves)
	errors := c["cursor_errors"] - start["cursor_errors"]
	s.Check(errors == 0, "the guest's cursor updates all succeed, %d fail", errors)
	s.counters(g)
}

// console waits until the guest has copied the host's console into its dumb
// buffer, when the host's fbdev client gives the device a framebuffer device
// within 5 s of its card. If the copy takes over 30 s, it writes the guest's
// state to console.log, as blocked does.
func (s *gpuSuite) console(g *harness.Guest) bool {
	if !harness.Wait(hasFB, 5*time.Second, 100*time.Millisecond) {
		fmt.Println("console: the device has no framebuffer device, so no console is copied")
		return true
	}
	start := time.Now()
	ok := harness.Wait(func() bool { return g.Counters()["transfers"] > 0 }, 30*time.Second, 200*time.Millisecond)
	if ok {
		fmt.Printf("console: the guest copied the host's console after %.1f s\n", time.Since(start).Seconds())
		return true
	}
	s.blocked(g, "console.log")
	return s.Check(false, "the guest copies the host's console within 30 s, see console.log")
}

// hasFB reports whether a framebuffer device of the host's virtio_gpu exists,
// which DRM's fbdev emulation names after the driver.
func hasFB() bool {
	for _, name := range harness.Glob("/sys/class/graphics/fb*/name") {
		if harness.Read(name) == "virtio_gpudrmfb" {
			return true
		}
	}
	return false
}

// blocked writes the guest's blocked tasks, its kernel log, its counters and
// its VFIO counters to a file.
func (s *gpuSuite) blocked(g *harness.Guest, file string) {
	out := g.Output("echo w > /proc/sysrq-trigger; sleep 1; dmesg | tail -n 400; cat /proc/vduse_guest; cat /proc/vfio_uml", time.Minute)
	if out == "" {
		fmt.Println("the guest's shell does not answer, so its blocked tasks are unknown")
		return
	}
	os.WriteFile(filepath.Join(s.dir, file), []byte(out), 0644)
	fmt.Printf("the guest's blocked tasks are in %s\n", file)
}

var kmsDumbRE = regexp.MustCompile(`(?m)^kms-dumb: (\d+) frames in ([0-9.]+) s, ([0-9.]+) Hz$`)

// gpuTestDumb runs testprogs/kms-dumb on the host's DRM card of the device,
// in a guest that gives the device its connectors as scanouts. The program
// shows a dumb buffer, a 2D resource whose backing virtio_gpu maps through
// the device's bounce region, and marks a moving bar dirty on each frame. The
// guest copies each frame's damage from the backing into its own dumb
// buffer, and shows a dumb cursor that moves with the bar.
func gpuTestDumb(s *gpuSuite) {
	const frames = 300
	if s.device == "" {
		fmt.Println("the dumb test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/kms-dumb")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	card := s.card(node)
	if card == "" {
		return
	}

	if !s.console(g) {
		return
	}
	start := g.Counters()
	out := s.runMesa("kms-dumb.log", prog, card, strconv.Itoa(frames))
	m := kmsDumbRE.FindStringSubmatch(out)
	if !s.Check(m != nil, "kms-dumb draws %d frames, see kms-dumb.log", frames) {
		s.blocked(g, "blocked.log")
		return
	}
	fmt.Printf("dumb: %s frames at %s Hz\n", m[1], m[3])
	var c map[string]int64
	ok := harness.Wait(func() bool {
		c = g.Counters()
		return c["transfers"]-start["transfers"] >= frames
	}, 2*time.Second, 100*time.Millisecond)
	s.Check(ok, "the guest copies each frame's damage, %d transfers for %d frames",
		c["transfers"]-start["transfers"], frames)
	updates := c["cursor_updates"] - start["cursor_updates"]
	moves := c["cursor_moves"] - start["cursor_moves"]
	s.Check(updates >= 1 && moves >= frames-1,
		"the guest shows the dumb cursor and moves it, %d updates and %d moves", updates, moves)
	errors := c["cursor_errors"] - start["cursor_errors"]
	s.Check(errors == 0, "the guest's cursor updates all succeed, %d fail", errors)
	s.counters(g)
}

// card returns the DRM card that virtio_gpu registers next to a render node,
// for a device with scanouts.
func (s *gpuSuite) card(node string) string {
	cards := harness.Glob(filepath.Join("/sys/class/drm", filepath.Base(node), "device/drm/card*"))
	if !s.Check(len(cards) > 0, "virtio_gpu registers a card next to %s", node) {
		return ""
	}
	return "/dev/dri/" + filepath.Base(cards[0])
}

// gpuTestDisplayBench runs vkmark's default scenes on the host's DRM card of
// the device, in a guest that gives the device its connectors as scanouts.
// RADV renders the frames through native context. With mailbox presentation,
// vkmark flips a frame only when no flip is pending and drops the others, so
// it need not wait for each flip, and its scores measure rendering with the
// display in use. They compare with the same command on the iGPU natively.
func gpuTestDisplayBench(s *gpuSuite) {
	if s.device == "" {
		fmt.Println("the display-bench test needs -device, so it is skipped")
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	card := s.card(node)
	if card == "" {
		return
	}

	before := s.commands(g)
	flips := g.Counters()["flips"]
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	cmd := s.mesaCommand(ctx, "vkmark", "--winsys", "kms", "-p", "mailbox",
		"--winsys-options", "kms-drm-device="+card)
	out, err := cmd.CombinedOutput()
	os.WriteFile(filepath.Join(s.dir, "vkmark.log"), out, 0644)
	log := string(out)
	s.Check(err == nil, "vkmark finishes%s, see vkmark.log", errSuffix(err))
	s.Check(strings.Contains(log, "RADV"), "vkmark uses RADV")
	s.Check(!strings.Contains(log, "DEVICE_LOST"), "the device is never lost")

	for _, m := range vkmarkSceneRE.FindAllStringSubmatch(log, -1) {
		fmt.Printf("vkmark: %-10s %s: %s FPS, %s ms\n", m[1], m[2], m[3], m[4])
	}
	m := vkmarkScoreRE.FindStringSubmatch(log)
	score := 0
	if m != nil {
		score, _ = strconv.Atoi(m[1])
	}
	s.Check(score > 0, "vkmark reports a score, %d", score)
	c := g.Counters()
	served := c["commands"] - before
	s.Check(before >= 0 && served > 1000, "the guest serves vkmark's commands, %d", served)
	s.Check(c["flips"]-flips > 0, "the guest shows vkmark's frames, %d that the host waited for", c["flips"]-flips)
	if n := c["flips_timed"]; n > 0 {
		fmt.Printf("display-bench: in the guest, a flip's commit takes %d us and its flip comes %d us after its command\n",
			c["flip_commit_us"]/n, c["flip_wait_us"]/n)
	}
	s.checkHostVisible(g, card)
}

// gpuTestTeardown runs testprogs/vk-blobs, which exits with host-visible
// buffers that it never freed, and removes the device from the vDPA bus as
// soon as the program exits, while virtio_gpu still frees the buffers. The
// guest gives the device its connectors as scanouts, and it attaches the
// device again for each round. After each removal, the host's kernel must
// not have logged a warning, which it does when a blob still holds its
// allocation in the host-visible region as the device goes away.
func gpuTestTeardown(s *gpuSuite) {
	const rounds, buffers = 10, 512
	if s.device == "" {
		fmt.Println("the teardown test needs -device, so it is skipped")
		return
	}
	prog := filepath.Join(harness.RepoRoot(), "build/vk-blobs")
	if !s.Check(harness.Exists(prog), "%s is built, with make -C testprogs", prog) {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	for i := 1; i <= rounds && s.ctx.Err() == nil; i++ {
		mark := harness.KernelMark()
		node := s.attach()
		if node == "" {
			return
		}
		file := fmt.Sprintf("vk-blobs-%d.log", i)
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		cmd := s.mesaCommand(ctx, prog, node, strconv.Itoa(buffers))
		out, err := cmd.CombinedOutput()
		cancel()
		if !s.Check(err == nil, "round %d: vk-blobs maps %d buffers and exits%s, see %s",
			i, buffers, errSuffix(err), file) {
			os.WriteFile(filepath.Join(s.dir, file), out, 0644)
			return
		}
		if !s.released() {
			return
		}
		err = harness.Detach(gpuName, false)
		os.WriteFile(filepath.Join(s.dir, file), out, 0644)
		if !s.Check(err == nil, "round %d: vdpa dev del removes the device%s", i, errSuffix(err)) {
			return
		}
		warnings := harness.Warnings(harness.KernelLogSince(mark))
		for _, w := range warnings {
			fmt.Println("warning: " + w)
		}
		if !s.Check(len(warnings) == 0, "round %d: the host's kernel logs no warning as the device is removed", i) {
			return
		}
		if !s.Check(g.Running(), "round %d: the guest keeps running", i) {
			return
		}
	}
}

var simpleEGLRE = regexp.MustCompile(`(?m)^(\d+) frames in (\d+) seconds: ([0-9.]+) fps$`)

// gpuTestWeston runs weston's DRM backend on the host's DRM card of the
// device, in a guest that gives the device its connectors as scanouts, with
// weston-simple-egl in full screen on it. Weston and the client render
// through radeonsi and native context, and the guest flips weston's frames.
// Weston runs as root with libseat's noop backend, which opens the card and
// the host's input devices directly, without a session.
func gpuTestWeston(s *gpuSuite) {
	const socket = "invirtio-test"
	if s.device == "" {
		fmt.Println("the weston test needs -device, so it is skipped")
		return
	}
	for _, prog := range []string{"weston", "weston-simple-egl"} {
		if !s.Check(harness.Run("sh", "-c", "command -v "+prog).Code == 0, "%s is installed", prog) {
			return
		}
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	card := s.card(node)
	if card == "" || !s.console(g) {
		return
	}

	rundir, err := os.MkdirTemp("", "invirtio-weston-")
	if !s.Check(err == nil, "a runtime directory is made%s", errSuffix(err)) {
		return
	}
	defer os.RemoveAll(rundir)
	env := []string{"XDG_RUNTIME_DIR=" + rundir, "LIBSEAT_BACKEND=noop",
		"WAYLAND_DISPLAY=" + socket}
	start := g.Counters()
	weston := s.mesaCommand(context.Background(), "weston", "--backend=drm",
		"--drm-device="+filepath.Base(card), "--continue-without-input", "--idle-time=0",
		"--socket="+socket, "--log="+filepath.Join(s.dir, "weston.log"))
	weston.Env = append(weston.Env, env...)
	err = weston.Start()
	if !s.Check(err == nil, "weston starts%s", errSuffix(err)) {
		return
	}
	exited := make(chan error, 1)
	go func() { exited <- weston.Wait() }()
	defer func() {
		weston.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exited:
			s.Check(err == nil, "weston exits%s, see weston.log", errSuffix(err))
		case <-time.After(10 * time.Second):
			weston.Process.Kill()
			<-exited
			s.Check(false, "weston exits within 10 s, see weston.log")
		}
		s.counters(g)
	}()
	// A weston that exits while it starts ends the wait.
	var westonErr error
	gone := false
	ok := harness.Wait(func() bool {
		select {
		case westonErr = <-exited:
			gone = true
			return true
		default:
			return harness.Exists(filepath.Join(rundir, socket))
		}
	}, 20*time.Second, 100*time.Millisecond)
	if gone {
		exited <- westonErr
	}
	if !s.Check(ok && !gone, "weston opens its socket, see weston.log") {
		return
	}

	// The client buffers its output and writes it when it exits, which it
	// does in order on SIGINT.
	ctx, cancel := context.WithTimeout(s.ctx, 11*time.Second)
	client := s.mesaCommand(ctx, "weston-simple-egl", "-f")
	client.Cancel = func() error { return client.Process.Signal(os.Interrupt) }
	client.WaitDelay = 5 * time.Second
	client.Env = append(client.Env, env...)
	out, _ := client.CombinedOutput()
	cancel()
	os.WriteFile(filepath.Join(s.dir, "simple-egl.log"), out, 0644)
	m := simpleEGLRE.FindAllStringSubmatch(string(out), -1)
	if !s.Check(len(m) > 0, "weston-simple-egl reports its frame rate, see simple-egl.log") {
		s.blocked(g, "blocked.log")
		return
	}
	fps, _ := strconv.ParseFloat(m[len(m)-1][3], 64)
	fmt.Printf("weston: weston-simple-egl draws %.1f fps in full screen\n", fps)
	log, _ := os.ReadFile(filepath.Join(s.dir, "weston.log"))
	s.Check(bytes.Contains(log, []byte("radeonsi")), "weston renders with radeonsi, see weston.log")
	c := g.Counters()
	flips := c["flips"] - start["flips"]
	s.Check(fps > 30 && flips > 300, "the guest shows weston's frames, %.1f fps and %d flips that the host waited for", fps, flips)
}

var glmark2ScoreRE = regexp.MustCompile(`(?m)^\s*glmark2 Score: (\d+)\s*$`)
var glRendererRE = regexp.MustCompile(`(?m)^\s*GL_RENDERER:.*radeonsi`)

// gpuTestGLBench runs glmark2's default scenes off-screen with radeonsi
// through native context on the host's DRM card of the device, and reports
// the score, which compares with the same command on the iGPU natively.
func gpuTestGLBench(s *gpuSuite) {
	s.glmark2("gl-bench", false)
}

// gpuTestGLDisplayBench runs glmark2's default scenes on the guest's
// connector through KMS, with mailbox swaps so that it need not wait for
// each flip, and reports the score.
func gpuTestGLDisplayBench(s *gpuSuite) {
	s.glmark2("gl-display-bench", true)
}

// glmark2 runs glmark2's default scenes on the host's DRM card of the device,
// in a guest that gives the device its connectors as scanouts, either
// off-screen or on the display.
func (s *gpuSuite) glmark2(test string, display bool) {
	if s.device == "" {
		fmt.Printf("the %s test needs -device, so it is skipped\n", test)
		return
	}
	if !s.Check(harness.Run("sh", "-c", "command -v glmark2-drm").Code == 0,
		"glmark2-drm is installed") {
		return
	}
	if !s.Check(harness.Exists(filepath.Join(s.mesa, "lib/gbm")),
		"the Mesa prefix %s is built", s.mesa) {
		return
	}
	g := s.startGuest("2G", true)
	if g == nil {
		return
	}
	node := s.attach()
	if node == "" {
		return
	}
	card := s.card(node)
	if card == "" {
		return
	}

	// The primary planes of virtio-gpu take only XRGB8888, which an EGL
	// config without alpha renders.
	args := []string{"--winsys-options", "drm-device=" + card, "--visual-config", "alpha=0"}
	if display {
		args = append(args, "--swap-mode", "mailbox")
	} else {
		args = append(args, "--off-screen")
	}
	before := g.Counters()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	cmd := s.mesaCommand(ctx, "glmark2-drm", args...)
	out, err := cmd.CombinedOutput()
	cancel()
	os.WriteFile(filepath.Join(s.dir, "glmark2.log"), out, 0644)
	log := string(out)
	s.Check(err == nil, "glmark2 finishes%s, see glmark2.log", errSuffix(err))
	s.Check(glRendererRE.MatchString(log), "glmark2 uses radeonsi")
	s.Check(!strings.Contains(log, "Error:"), "glmark2 reports no errors, see glmark2.log")

	for _, m := range vkmarkSceneRE.FindAllStringSubmatch(log, -1) {
		fmt.Printf("%s: %-10s %s: %s FPS, %s ms\n", test, m[1], m[2], m[3], m[4])
	}
	m := glmark2ScoreRE.FindStringSubmatch(log)
	score := 0
	if m != nil {
		score, _ = strconv.Atoi(m[1])
	}
	s.Check(score > 0, "glmark2 reports a score, %d", score)
	after := g.Counters()
	served := after["commands"] - before["commands"]
	s.Check(served > 1000, "the guest serves glmark2's commands, %d", served)
	if display {
		flips := after["flips"] - before["flips"]
		s.Check(flips > 0, "the guest shows glmark2's frames, %d that the host waited for", flips)
	}
	s.checkHostVisible(g, card)
}

// checkHostVisible checks that virtio_gpu frees every resource of a card once
// its users exit, and reads the card's host-visible allocations from debugfs
// into host-visible-mm.log, which then has none. The allocations are read
// once the guest holds no resources, so that no blob is being freed then.
func (s *gpuSuite) checkHostVisible(g *harness.Guest, card string) {
	ok := harness.Wait(func() bool { return g.Counters()["resources"] == 0 }, 5*time.Second, 100*time.Millisecond)
	s.Check(ok, "virtio_gpu frees its resources, %d left in the guest", g.Counters()["resources"])
	time.Sleep(200 * time.Millisecond)
	b, err := os.ReadFile(filepath.Join("/sys/kernel/debug/dri",
		strings.TrimPrefix(filepath.Base(card), "card"), "virtio-gpu-host-visible-mm"))
	os.WriteFile(filepath.Join(s.dir, "host-visible-mm.log"), b, 0644)
	mm := string(b)
	used := strings.Count(mm, ": used\n")
	s.Check(err == nil && strings.Contains(mm, "total: ") && used == 0,
		"virtio_gpu frees the host-visible blobs, %d left, see host-visible-mm.log", used)
}
