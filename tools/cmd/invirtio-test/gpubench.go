package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"invirtio/internal/bench"
	"invirtio/internal/harness"
	"invirtio/internal/pci"
	"invirtio/internal/record"
	"invirtio/internal/sysfs"
	"invirtio/internal/vdpa"
)

func init() {
	register("bench-gpu", "benchmark the VDUSE virtio-gpu backend against the host's amdgpu", cmdBenchGpu)
	register("bench-gpu-summary", "print the results of bench-gpu again", cmdBenchGpuSummary)
}

const (
	gpuBenchName = "vgpu-bench"
	// The cgroup of each guest, whose CPU time and memory the results
	// record.
	gpuBenchCgroup = "/sys/fs/cgroup/invirtio-bench-gpu"
	// The memory of each guest, as invirtio gives a GPU's guest.
	gpuBenchMem = "4G"
	// The parameter that decides whether DRM drivers create a framebuffer
	// device.
	gpuFbdevParam = "/sys/module/drm_kms_helper/parameters/fbdev_emulation"
	// The directory that the firmware loader searches before /lib/firmware.
	gpuFirmwareParam = "/sys/module/firmware_class/parameters/path"
	// The host's policy for huge pages of shared memory, which decides
	// whether UML's request for huge pages of its memory file is granted.
	gpuShmemHuge = "/sys/kernel/mm/transparent_hugepage/shmem_enabled"
)

var gpuBenchTargets = []string{"native", "invirtio", "hardened"}

// A gpuBenchJob is one measurement, run against every target. Run returns
// the job's metrics, and writes the program's output to log.
type gpuBenchJob struct {
	bench.Job
	run func(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error)
	// check, if set, checks the results of the GPU's work after each run,
	// outside of the run's measurements, and adds its output to log.
	check func(s *gpuBenchSuite, t *gpuBenchTarget, log string) error
}

var gpuBenchJobs = []gpuBenchJob{
	{bench.Job{Name: "submit", About: "the round trip of a submission that fills 4 bytes and its fence, from testprogs/vk-submit",
		Metrics: []string{"mean_us", "p50_us", "p99_us", "pkg_w"}}, gpuBenchSubmit, nil},
	{bench.Job{Name: "vkmark", About: "vkmark's default scenes headless through RADV",
		Metrics: []string{"score", "pkg_w"}}, gpuBenchVkmark, nil},
	{bench.Job{Name: "glmark2", About: "glmark2's default scenes off-screen through radeonsi",
		Metrics: []string{"score", "pkg_w"}}, gpuBenchGlmark2, nil},
	{bench.Job{Name: "llm", About: "llama-bench's prompt processing and generation with the model of -model through RADV",
		Metrics: []string{"pp_tps", "tg_tps", "pkg_w"}}, gpuBenchLLM, gpuCheckLLM},
	{bench.Job{Name: "webgl", About: "the WebGL Aquarium in headless Chrome through ANGLE and radeonsi, from testprogs/webgl-bench.html",
		Metrics: []string{"fps", "pkg_w"}}, gpuBenchWebGL, nil},
}

const (
	// The tokens of the prompt and of the generation that llama-bench
	// times, and its repetitions of each.
	llmPrompt = 512
	llmGen    = 128
	llmReps   = 3
	// The seconds that webgl-bench.html renders before it counts frames,
	// and the seconds that it counts them.
	webglWarmup  = 5
	webglSeconds = 20
)

// gpuBenchTarget is the GPU as the jobs of one target reach it: the sysfs
// drm directory of its DRM nodes, and for a guest target, the guest and its
// cgroup.
type gpuBenchTarget struct {
	drm    string
	guest  *harness.Guest
	cgroup string
}

type gpuBenchSuite struct {
	out    string
	device string
	rom    string
	mesa   string
	size   string
	dpm    string
	mem    string
	model  string
	chrome string
	fish   int
	// user is the uid:gid of the user who ran bench-gpu through sudo, whom
	// Chrome runs as.
	user string
	// firmware is the amdgpu_firmware_info of the first target, which every
	// target must match.
	firmware string
	// glSurface is the size that glmark2 rendered at on the first target,
	// which every target must match.
	glSurface string
	// llmText is the text that llama-simple generated on the first target,
	// which every target must match.
	llmText string
	// submits is the number of submissions that vk-submit times.
	submits int
	// builds holds the build directory of each guest target.
	builds  map[string]string
	opts    *bench.Options
	jobs    []gpuBenchJob
	results bench.Results
	logDir  string
	memory  *harness.GuestMemory
	// gpuLost is set when a guest did not power off in order, which leaves
	// an iGPU unusable until the host reboots.
	gpuLost bool
	// ctx ends on a signal, which stops a running job, and the target that
	// runs then fails and cleans up.
	ctx context.Context
}

func cmdBenchGpu(args []string) error {
	root := harness.RepoRoot()
	fs := newFlags("bench-gpu", `
usage: invirtio-test bench-gpu [options] [<target>...]

Benchmark a GPU through the VDUSE virtio-gpu backend against the host's
amdgpu on the same GPU. Each target is one of:
  native    the GPU on the host's amdgpu
  invirtio  the GPU driven by the guest that -guest built, through the
            host's virtio_gpu and native context
  hardened  the same with the guest that -hardened-guest built, which
            scripts/invirtio-build-guest.sh -H -t amdgpu builds

The default is every target. Each round brings up every target once and
runs its jobs -reps times, and every other round runs the targets in the
reverse order. The GPU moves between amdgpu and vfio-pci as the targets
need, and goes back to amdgpu at the end. Each guest target starts its own
guest under the launcher with -mem of memory and the GPU's connectors as
scanouts, as invirtio enable starts a GPU's guest, and stops it at the end
of its round. Every target runs the programs with the Mesa of -mesa and
only the GPU's DRM nodes in /dev/dri. A guest that does not power off in
order ends the run, since an iGPU is then unusable until the host reboots.

The programs run on -app-cpus. The GPU's interrupts go to -device-cpu, and
the guest runs there with its VDUSE interrupts. Each target sets the GPU's
power_dpm_force_performance_level to -dpm, natively or in the guest. Over
the whole run of its program, from its start to its exit, which includes
its startup and loading as well as what its own metrics measure, each run
records how many of the host's CPUs were busy and how many of each
set's, the average power of the CPU package from RAPL, and with a guest,
how many CPUs the guest's cgroup took, how busy the guest's own CPU was,
and how many DMA buffers it mapped each second. During the run, every CPU
uses the performance governor, boost is as -boost says, and irqbalance is
stopped. A summary's values are means over the rounds.

The display manager must be stopped, and nothing else may use the GPU.
During the run, the framebuffer console is unbound and DRM drivers create
no framebuffer device, so that neither the host's amdgpu nor its
virtio_gpu draws a console, as the guest does not. The output directory gets
each program's output, the guests' consoles, results.json, runs.csv with
one metric of one run on each line, and the summary, which
bench-gpu-summary prints again. Run as root on the linux-host kernel, with
vkmark and glmark2-drm, and testprogs built. The llm job needs
scripts/llama-build.sh, and the webgl job scripts/webgl-fetch.sh. The
webgl job runs Chrome as the user who ran bench-gpu through sudo, with
Chrome's sandbox.

Jobs:`+gpuBenchJobList())
	out := fs.String("out", filepath.Join(root, "build/bench-gpu"), "the output directory")
	device := fs.String("device", "0000:01:00.0", "the PCI address of the GPU")
	rom := fs.String("rom", "", "the VBIOS image that the guests see as the GPU's ROM, which an APU's GPU needs")
	guest := fs.String("guest", filepath.Join(root, "linux-uml/build-amdgpu"), "the build directory of the invirtio target's guest")
	hardened := fs.String("hardened-guest", filepath.Join(root, "linux-uml/build-amdgpu-hardened"), "the build directory of the hardened target's guest")
	mesa := fs.String("mesa", filepath.Join(root, "build/mesa"), "the prefix of the Mesa that scripts/mesa-build.sh built")
	size := fs.String("size", "1920x1080", "the size of vkmark's frames and of Chrome's window, where glmark2-drm renders at the mode of the GPU's connector")
	dpm := fs.String("dpm", "profile_standard", "the GPU's power_dpm_force_performance_level, or keep to leave it as it is")
	submits := fs.Int("submits", 20000, "the submissions that the submit job times in each run")
	mem := fs.String("mem", gpuBenchMem, "the memory of each guest")
	model := fs.String("model", filepath.Join(root, "build/llm/Llama-3.2-1B-Instruct-Q4_K_M.gguf"), "the model that the llm job runs, which scripts/llama-build.sh downloads")
	chrome := fs.String("chrome", filepath.Join(root, "build/chrome/chrome-linux64/chrome"), "the Chrome that the webgl job runs, which scripts/webgl-fetch.sh downloads")
	fish := fs.Int("fish", 5000, "the fish in the aquarium of the webgl job")
	jobs := fs.String("jobs", "", "run only the jobs whose names contain one of these comma-separated strings")
	opts := bench.AddFlags(fs, 5, 1, false)
	fs.Parse(args)
	targets := fs.Args()
	if len(targets) == 0 {
		targets = gpuBenchTargets
	}
	for i, t := range targets {
		if !slices.Contains(gpuBenchTargets, t) || slices.Contains(targets[:i], t) {
			fs.Usage()
			os.Exit(2)
		}
	}
	if !regexp.MustCompile(`^[0-9]+x[0-9]+$`).MatchString(*size) || *submits < 1 || *fish < 1 {
		fs.Usage()
		os.Exit(2)
	}
	if err := opts.Check(); err != nil {
		return err
	}
	requireRoot()

	s := &gpuBenchSuite{dpm: *dpm, size: *size, submits: *submits, mem: *mem, fish: *fish, opts: opts,
		builds: map[string]string{"invirtio": *guest, "hardened": *hardened}}
	for _, j := range gpuBenchJobs {
		for _, want := range strings.Split(*jobs, ",") {
			if strings.Contains(j.Name, want) {
				s.jobs = append(s.jobs, j)
				break
			}
		}
	}
	var err error
	if s.device, err = pci.NormalizeAddress(*device); err != nil {
		return err
	}
	if *rom != "" {
		if s.rom, err = filepath.Abs(*rom); err != nil {
			return err
		}
	}
	if s.mesa, err = filepath.Abs(*mesa); err != nil {
		return err
	}
	if s.model, err = filepath.Abs(*model); err != nil {
		return err
	}
	if s.chrome, err = filepath.Abs(*chrome); err != nil {
		return err
	}
	if s.out, err = filepath.Abs(*out); err != nil {
		return err
	}
	if err := s.check(targets); err != nil {
		return err
	}
	if err := harness.Modprobe("vduse", "vdpa", "virtio_vdpa", "virtio_gpu", "vfio-pci", "amdgpu"); err != nil {
		return err
	}
	if err := os.MkdirAll(s.out, 0755); err != nil {
		return err
	}
	if err := harness.TeeOutput(filepath.Join(s.out, "bench.log")); err != nil {
		return err
	}
	if s.logDir, err = harness.MakeLogDir(gpuBenchName); err != nil {
		return err
	}
	defer os.RemoveAll(s.logDir)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	s.ctx = ctx
	tuning, err := opts.Tune()
	if err != nil {
		return err
	}
	defer tuning.Restore()
	if bind := sysfs.FramebufferConsole(); bind != "" && harness.Read(bind) == "1" {
		if err := harness.Write(bind, "0"); err != nil {
			return err
		}
		defer harness.Write(bind, "1")
	}
	defer s.returnToHost()
	// The host's amdgpu loads the pinned firmware that the guests load. A
	// write of no bytes changes nothing, so an empty path is restored with a
	// NUL, which the parameter copies up to.
	fw := harness.Read(gpuFirmwareParam)
	if err := harness.Write(gpuFirmwareParam, filepath.Join(root, "linux-firmware")); err != nil {
		return err
	}
	defer harness.Write(gpuFirmwareParam, fw+"\x00")
	fbdev := harness.Read(gpuFbdevParam)
	if err := harness.Write(gpuFbdevParam, "N"); err != nil {
		return err
	}
	defer harness.Write(gpuFbdevParam, fbdev)
	// A GPU on amdgpu probes again, without its framebuffer device.
	if pci.Driver(s.device) == "amdgpu" {
		if err := pci.BindNative(s.device); err != nil {
			return err
		}
	}
	s.results.Env = s.env(targets)
	s.results.Targets = targets
	if p := s.results.Env["shmem_enabled"]; p == "never" || p == "deny" {
		fmt.Printf("warning: %s is %s, so guests run on 4K pages, which slows GPU access to guest memory\n", gpuShmemHuge, p)
	}

	for round := 1; round <= opts.Rounds; round++ {
		for _, name := range bench.Order(targets, round) {
			if ctx.Err() != nil {
				return errors.New("stopped by a signal")
			}
			fmt.Printf("== round %d: %s\n", round, name)
			in := bench.Instance{Target: name, Round: round}
			if name == "native" {
				err = s.runNative(&in)
			} else {
				err = s.runGuest(&in, s.builds[name])
			}
			if err != nil {
				return fmt.Errorf("round %d: %s: %v", round, name, err)
			}
			s.results.Instances = append(s.results.Instances, in)
			if err := s.results.Save(s.out); err != nil {
				return err
			}
		}
	}
	summary := s.results.Summary(gpuBenchJobDefs())
	fmt.Print(summary)
	return os.WriteFile(filepath.Join(s.out, "summary.txt"), []byte(summary), 0644)
}

func gpuBenchJobList() string {
	var b strings.Builder
	for _, j := range gpuBenchJobs {
		fmt.Fprintf(&b, "\n  %-8s %s", j.Name, j.About)
	}
	return b.String()
}

func gpuBenchJobDefs() []bench.Job {
	var jobs []bench.Job
	for _, j := range gpuBenchJobs {
		jobs = append(jobs, j.Job)
	}
	return jobs
}

// check checks that the programs, the Mesa prefix and the guests are built,
// and that neither the display manager nor another program uses the GPU.
func (s *gpuBenchSuite) check(targets []string) error {
	if !pci.IsDisplay(s.device) {
		return fmt.Errorf("%s is not a display controller", s.device)
	}
	for _, tool := range []string{"vkmark", "glmark2-drm", "unshare", "taskset", "vdpa"} {
		if harness.Run("sh", "-c", "command -v "+tool).Code != 0 {
			return fmt.Errorf("%s is not installed", tool)
		}
	}
	root := harness.RepoRoot()
	if !harness.Exists(filepath.Join(root, "linux-firmware/amdgpu")) {
		return errors.New("linux-firmware/amdgpu does not exist, run download.sh")
	}
	for _, f := range []string{"build/vk-submit", "build/invirtio-launch"} {
		if !harness.Exists(filepath.Join(root, f)) {
			return fmt.Errorf("%s is not built", f)
		}
	}
	if !harness.Exists(filepath.Join(s.mesa, "lib/libvulkan_radeon.so")) {
		return fmt.Errorf("the Mesa prefix %s is not built", s.mesa)
	}
	for _, j := range s.jobs {
		switch j.Name {
		case "llm":
			for _, f := range []string{llamaBench(), llamaSimple(), s.model} {
				if !harness.Exists(f) {
					return fmt.Errorf("%s does not exist, run scripts/llama-build.sh", f)
				}
			}
		case "webgl":
			for _, f := range []string{s.chrome, aquariumPage()} {
				if !harness.Exists(f) {
					return fmt.Errorf("%s does not exist, run scripts/webgl-fetch.sh", f)
				}
			}
			if harness.Run("sh", "-c", "command -v setpriv").Code != 0 {
				return errors.New("setpriv is not installed")
			}
			uid, gid := os.Getenv("SUDO_UID"), os.Getenv("SUDO_GID")
			if uid == "" || gid == "" || uid == "0" {
				return errors.New("the webgl job runs Chrome as the user who ran bench-gpu through sudo, so run it through sudo from a user's account")
			}
			s.user = uid + ":" + gid
		}
	}
	for _, t := range targets {
		if b, ok := s.builds[t]; ok {
			for _, f := range []string{"linux", "initramfs/initramfs.cpio"} {
				if !harness.Exists(filepath.Join(b, f)) {
					return fmt.Errorf("the guest of the %s target has no %s in %s", t, f, b)
				}
			}
		}
	}
	if harness.Run("systemctl", "is-active", "--quiet", "display-manager").OK() {
		return errors.New("the display manager runs, so stop it first, as systemctl isolate multi-user.target does")
	}
	if pids := drmHolders(pci.Path(s.device, "drm")); len(pids) > 0 {
		return fmt.Errorf("the processes %s have the GPU's DRM nodes open", strings.Join(pids, ", "))
	}
	if vdpa.Exists(gpuBenchName) {
		return fmt.Errorf("/dev/vduse/%s exists, perhaps from an earlier run, so remove it first", gpuBenchName)
	}
	return nil
}

func (s *gpuBenchSuite) env(targets []string) map[string]string {
	env := bench.Environment()
	for k, v := range s.opts.Describe() {
		env[k] = v
	}
	env["gpu"] = strings.TrimSpace(harness.Run("lspci", "-nn", "-s", s.device).Stdout)
	env["rom"] = s.rom
	env["mesa"] = s.mesa
	env["firmware_path"] = harness.Read(gpuFirmwareParam)
	env["shmem_enabled"] = shmemHugePolicy(harness.Read(gpuShmemHuge))
	src := filepath.Join(harness.RepoRoot(), "build/mesa-src")
	env["mesa_commit"] = strings.TrimSpace(harness.Run("git", "-C", src, "log", "-1", "--format=%h %s").Stdout)
	env["packages"] = strings.TrimSpace(harness.Run("dpkg-query", "-W", "vkmark", "glmark2-drm").Stdout)
	env["size"] = s.size
	env["dpm"] = s.dpm
	env["mem"] = s.mem
	env["submits"] = strconv.Itoa(s.submits)
	root := harness.RepoRoot()
	for _, j := range s.jobs {
		switch j.Name {
		case "llm":
			env["model"] = s.model
			env["llama_commit"] = strings.TrimSpace(harness.Run("git", "-C", filepath.Join(root, "build/llama-src"), "describe", "--tags").Stdout)
		case "webgl":
			env["fish"] = strconv.Itoa(s.fish)
			env["chrome"] = strings.TrimSpace(harness.Run(s.chrome, "--version").Stdout)
			env["aquarium_commit"] = strings.TrimSpace(harness.Run("git", "-C", filepath.Join(root, "build/webgl-samples"), "rev-parse", "HEAD").Stdout)
		}
	}
	for _, t := range targets {
		if b, ok := s.builds[t]; ok {
			env["guest_"+t] = b
		}
	}
	return env
}

// shmemHugePolicy returns the selected policy of a transparent_hugepage
// setting, which shows its choices with the selected one in brackets.
func shmemHugePolicy(setting string) string {
	if _, rest, ok := strings.Cut(setting, "["); ok {
		if policy, _, ok := strings.Cut(rest, "]"); ok {
			return policy
		}
	}
	return setting
}

// meminfoField returns the value of a field of /proc/meminfo, or "".
func meminfoField(meminfo, field string) string {
	for _, line := range strings.Split(meminfo, "\n") {
		if name, value, ok := strings.Cut(line, ":"); ok && name == field {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// returnToHost binds the GPU to amdgpu again, unless a guest left it
// unusable, so that amdgpu creates its framebuffer device once more.
func (s *gpuBenchSuite) returnToHost() {
	if s.gpuLost {
		return
	}
	// A program that a signal or a timeout killed can still be closing its
	// DRM files.
	var pids []string
	if !harness.Wait(func() bool {
		pids = drmHolders(pci.Path(s.device, "drm"))
		return len(pids) == 0
	}, 30*time.Second, 200*time.Millisecond) {
		fmt.Printf("warning: the processes %s have the DRM nodes of %s open, so it stays on its driver\n", strings.Join(pids, ", "), s.device)
		return
	}
	if err := pci.BindNative(s.device); err != nil {
		fmt.Printf("warning: cannot give %s back to amdgpu: %v\n", s.device, err)
	}
}

// waitDRMNodes waits until a sysfs drm directory has a card and a render node,
// and their device files exist.
func waitDRMNodes(dir string) bool {
	return harness.Wait(func() bool {
		for _, pattern := range []string{"card*", "renderD*"} {
			nodes := harness.Glob(filepath.Join(dir, pattern))
			if len(nodes) == 0 || !harness.Exists("/dev/dri/"+filepath.Base(nodes[0])) {
				return false
			}
		}
		return true
	}, time.Minute, 200*time.Millisecond)
}

// drmNode returns the device file of a DRM node in a sysfs drm directory whose
// name matches pattern, or "".
func drmNode(dir, pattern string) string {
	nodes := harness.Glob(filepath.Join(dir, pattern))
	if len(nodes) == 0 {
		return ""
	}
	return "/dev/dri/" + filepath.Base(nodes[0])
}

// runNative runs the jobs with the GPU on the host's amdgpu, which probes
// it again first, as each guest target starts a new guest.
func (s *gpuBenchSuite) runNative(in *bench.Instance) error {
	if pids := drmHolders(pci.Path(s.device, "drm")); len(pids) > 0 {
		return fmt.Errorf("the processes %s have the GPU's DRM nodes open", strings.Join(pids, ", "))
	}
	if err := pci.BindNative(s.device); err != nil {
		return err
	}
	drm := pci.Path(s.device, "drm")
	if !waitDRMNodes(drm) {
		return fmt.Errorf("amdgpu made no DRM nodes for %s", s.device)
	}
	if s.dpm != "keep" {
		level := pci.Path(s.device, "power_dpm_force_performance_level")
		old := harness.Read(level)
		if err := harness.Write(level, s.dpm); err != nil {
			return fmt.Errorf("cannot set %s to %s: %v", level, s.dpm, err)
		}
		defer harness.Write(level, old)
	}
	if s.opts.DeviceCPU != "" {
		restore, err := bench.SteerIRQs(s.device, s.opts.DeviceCPU)
		if err != nil {
			return err
		}
		defer restore()
	}
	// The debugfs directory of a DRM device is named after its card's minor.
	minor := strings.TrimPrefix(filepath.Base(drmNode(drm, "card*")), "card")
	in.Info = map[string]string{
		"driver":                            pci.Driver(s.device),
		"power_dpm_force_performance_level": harness.Read(pci.Path(s.device, "power_dpm_force_performance_level")),
		"pp_dpm_sclk":                       harness.Read(pci.Path(s.device, "pp_dpm_sclk")),
		"firmware":                          harness.Read(filepath.Join("/sys/kernel/debug/dri", minor, "amdgpu_firmware_info")),
	}
	if err := s.checkFirmware(in.Info["firmware"]); err != nil {
		return err
	}
	return s.runJobs(in, &gpuBenchTarget{drm: drm})
}

// checkFirmware checks that a target reports the firmware versions of the
// GPU, and that they are the versions of the first target.
func (s *gpuBenchSuite) checkFirmware(info string) error {
	if info == "" {
		return errors.New("the GPU's amdgpu_firmware_info cannot be read")
	}
	if s.firmware == "" {
		s.firmware = info
		return nil
	}
	first, lines := strings.Split(s.firmware, "\n"), strings.Split(info, "\n")
	for i := range max(len(first), len(lines)) {
		var a, b string
		if i < len(first) {
			a = strings.TrimSpace(first[i])
		}
		if i < len(lines) {
			b = strings.TrimSpace(lines[i])
		}
		if a != b {
			return fmt.Errorf("the GPU's firmware differs from the first target's, %q against %q", b, a)
		}
	}
	return nil
}

// gpuFaultRE matches what a kernel log or a program's output reports when the
// GPU hangs, faults or resets, loses fence interrupts, or drops a submission,
// or a context is lost.
var gpuFaultRE = regexp.MustCompile(`(?i)ring \S+ timeout|gpu reset|gpu recovery|page[ _]fault|fallback timer expired|CS has been rejected|context is lost|DEVICE_LOST`)

// gpuFaults returns the lines that report a fault of the GPU at a PCI
// address. An IOMMU fault counts only when it names that address.
func gpuFaults(lines []string, device string) []string {
	var found []string
	for _, l := range lines {
		if gpuFaultRE.MatchString(l) && (!strings.Contains(l, "IO_PAGE_FAULT") || strings.Contains(l, device)) {
			found = append(found, l)
		}
	}
	return found
}

// kernelLogSince returns the host kernel's log after a mark, and false if the
// log does not hold the mark.
func kernelLogSince(mark string) ([]string, bool) {
	lines := harness.KernelLog()
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], mark) {
			return lines[i+1:], true
		}
	}
	return nil, false
}

// runGuest runs the jobs through a guest from a build directory, which it
// starts and stops.
func (s *gpuBenchSuite) runGuest(in *bench.Instance, build string) (err error) {
	harness.Cleanup(gpuBenchName)
	if pids := drmHolders(pci.Path(s.device, "drm")); len(pids) > 0 {
		return fmt.Errorf("the processes %s have the GPU's DRM nodes open", strings.Join(pids, ", "))
	}
	// An empty cgroup that an earlier run left is removed.
	os.Remove(gpuBenchCgroup)
	if err := os.Mkdir(gpuBenchCgroup, 0755); err != nil {
		return err
	}
	// The cgroup stays busy until the guest's last process has exited.
	defer harness.Wait(func() bool {
		err := os.Remove(gpuBenchCgroup)
		return err == nil || os.IsNotExist(err)
	}, 10*time.Second, 100*time.Millisecond)

	dev := s.device + ",wc_bars=0x1"
	if s.rom != "" {
		dev += ",rom=" + s.rom
	}
	l := harness.Launch{
		Build:   build,
		Type:    "gpu",
		Name:    gpuBenchName,
		Options: "display",
		LogDir:  s.logDir,
		Devices: []string{dev},
		Args:    []string{"mem=" + s.mem, "init_shell", "drm_kms_helper.fbdev_emulation=0"},
		Cgroup:  gpuBenchCgroup,
		Memlock: (&record.Device{Type: "gpu", Memory: s.mem}).MemlockMiB(),
	}
	if s.opts.DeviceCPU != "" {
		l.Args = append(l.Args, "cpu_pin="+s.opts.DeviceCPU)
		l.IRQCPUs = s.opts.DeviceCPU
	}
	g, err := harness.LaunchGuest(filepath.Join(s.out, fmt.Sprintf("guest-%s-%d.log", in.Target, in.Round)), l)
	if err != nil {
		return err
	}
	attached := false
	defer func() {
		err = errors.Join(err, s.stopGuest(g, attached))
	}()
	if !g.WaitFor(gpuBenchName+": created gpu device", 2*time.Minute) ||
		!strings.Contains(g.Output("echo ready", time.Minute), "ready") {
		return fmt.Errorf("the guest did not create its device, see %s", g.Path)
	}
	in.Info = map[string]string{}
	if s.dpm != "keep" {
		out := g.Output("for f in /sys/class/drm/card*/device/power_dpm_force_performance_level; do echo "+
			s.dpm+" > $f; cat $f; done", 10*time.Second)
		if strings.TrimSpace(out) != s.dpm {
			return fmt.Errorf("the guest cannot set power_dpm_force_performance_level to %s, it reads %q", s.dpm, strings.TrimSpace(out))
		}
	}
	in.Info["power_dpm_force_performance_level"] = strings.TrimSpace(g.Output("cat /sys/class/drm/card*/device/power_dpm_force_performance_level", 10*time.Second))
	in.Info["pp_dpm_sclk"] = strings.TrimSpace(g.Output("cat /sys/class/drm/card*/device/pp_dpm_sclk", 10*time.Second))
	in.Info["guest_version"] = strings.TrimSpace(g.Output("cat /proc/version", 10*time.Second))
	in.Info["guest_cmdline"] = strings.TrimSpace(g.Output("cat /proc/cmdline", 10*time.Second))
	in.Info["firmware"] = strings.TrimSpace(g.Output("for d in /sys/kernel/debug/dri/*; do "+
		"[ -e $d/amdgpu_firmware_info ] && cat $d/amdgpu_firmware_info && break; done", 10*time.Second))
	if err := s.checkFirmware(in.Info["firmware"]); err != nil {
		return err
	}

	// The backing of 2D resources stays in the bounce region, and the size
	// can only be set before the device's first attach.
	if err := harness.Write(filepath.Join("/sys/class/vduse", gpuBenchName, "bounce_size"), strconv.Itoa(gpuBounceSize)); err != nil {
		return err
	}
	// The device may be on the bus even when the attach fails.
	attached = true
	if err := harness.Attach(gpuBenchName); err != nil {
		return err
	}
	drm := filepath.Join("/sys/bus/vdpa/devices", gpuBenchName, "drm")
	if !waitDRMNodes(drm) {
		return errors.New("virtio_gpu made no DRM nodes for the device")
	}
	cpu := -1
	if s.opts.DeviceCPU != "" {
		cpu, _ = strconv.Atoi(s.opts.DeviceCPU)
	}
	if err := harness.PlaceIRQs(gpuBenchName, cpu); err != nil {
		return err
	}

	s.memory = &harness.GuestMemory{Mem: s.mem}
	defer func() { s.memory = nil }()
	s.memory.SampleGuest(g.Output("cat /proc/meminfo", 10*time.Second))
	start := gpuGuestState(g, nil)
	if err := s.runJobs(in, &gpuBenchTarget{drm: drm, guest: g, cgroup: gpuBenchCgroup}); err != nil {
		return err
	}
	in.Counters = gpuGuestState(g, start)
	in.Info["shmem_huge_pages"] = meminfoField(harness.Read("/proc/meminfo"), "ShmemHugePages")
	if n := in.Counters["invalid_commands"]; n != 0 {
		return fmt.Errorf("the guest refused %d commands", n)
	}
	if err := s.memory.ReadCgroup(gpuBenchCgroup); err != nil {
		return err
	}
	in.Memory = s.memory
	fmt.Println("  memory: " + in.Memory.Summary())
	return nil
}

// stopGuest removes the device from the vDPA bus once no process has its
// DRM nodes open, and asks the guest to power off. A guest that does not
// power off in order is killed, and the GPU is then lost. If a process
// keeps the nodes open, the device stays on the bus, since removing
// virtio_gpu from under an open file breaks the host.
func (s *gpuBenchSuite) stopGuest(g *harness.Guest, attached bool) error {
	var errs []error
	drm := filepath.Join("/sys/bus/vdpa/devices", gpuBenchName, "drm")
	held := false
	if attached {
		var pids []string
		held = !harness.Wait(func() bool {
			pids = drmHolders(drm)
			return len(pids) == 0
		}, 30*time.Second, 200*time.Millisecond)
		if !held {
			if err := harness.Detach(gpuBenchName, !g.Running()); err != nil {
				errs = append(errs, err)
			}
		} else {
			errs = append(errs, fmt.Errorf("the processes %s keep the device's DRM nodes open, so it stays on the vDPA bus, remove it with vdpa dev del once they exit",
				strings.Join(pids, ", ")))
		}
	}
	// The launcher kills a guest that has not powered off within its own
	// timeout, and logs that it did.
	if g.Running() {
		g.Signal(syscall.SIGTERM)
		g.Wait(40 * time.Second)
	}
	g.Kill()
	log := g.Log()
	if g.ExitCode() != 0 || !strings.Contains(log, "reboot: Power down") || strings.Contains(log, "did not stop within") {
		s.gpuLost = true
		errs = append(errs, fmt.Errorf("the guest did not power off in order, so the GPU may be unusable until the host reboots, see %s", g.Path))
	}
	if !held {
		harness.Cleanup(gpuBenchName)
	}
	return errors.Join(errs...)
}

// gpuGuestState returns the guest's VDUSE and DMA counters, with the values
// of start under start_.
func gpuGuestState(g *harness.Guest, start map[string]int64) map[string]int64 {
	c := g.Counters()
	for k, v := range gpuGuestDMA(g) {
		c["dma_"+k] = v
	}
	for k, v := range start {
		c["start_"+k] = v
	}
	return c
}

func gpuGuestDMA(g *harness.Guest) map[string]int64 {
	return harness.ParseSection(g.Output("cat /proc/vfio_uml", 10*time.Second), "dma")
}

// gpuGuestCPU returns the busy and total ticks of the guest's CPUs.
func gpuGuestCPU(g *harness.Guest) (int64, int64) {
	return harness.ParseCPULine(strings.TrimSpace(g.Output("head -n 1 /proc/stat", 10*time.Second)))
}

// runJobs runs each job -reps times, with the CPU use and package power of
// each run, and with a guest, the guest's CPU use and DMA mappings.
func (s *gpuBenchSuite) runJobs(in *bench.Instance, t *gpuBenchTarget) error {
	for _, j := range s.jobs {
		for rep := 1; rep <= s.opts.Reps; rep++ {
			if s.ctx.Err() != nil {
				return errors.New("stopped by a signal")
			}
			var gbusy0, gtotal0 int64
			var dma0, counters0 map[string]int64
			if t.guest != nil {
				dma0 = gpuGuestDMA(t.guest)
				gbusy0, gtotal0 = gpuGuestCPU(t.guest)
				counters0 = t.guest.Counters()
			}
			log := filepath.Join(s.out, fmt.Sprintf("%s-%s-%d-%d.log", j.Name, in.Target, in.Round, rep))
			mark := harness.KernelMark()
			if t.guest != nil && !strings.Contains(t.guest.Output("dmesg -c > /dev/null && echo dmesg-cleared", 10*time.Second), "dmesg-cleared") {
				return fmt.Errorf("%s: the guest did not clear its kernel log", j.Name)
			}
			start := time.Now()
			meter := bench.StartMeter(s.opts.Sets(), t.cgroup)
			power := bench.StartPower()
			m, err := j.run(s, t, log)
			cpu := meter.Stop()
			watts, ok := power.Stop()
			elapsed := time.Since(start)
			if err == nil && j.check != nil {
				err = j.check(s, t, log)
			}
			if err != nil {
				return fmt.Errorf("%s: %v, see %s", j.Name, err, log)
			}
			// A process of the program that was killed can still be closing
			// its DRM files after the program's main process has exited.
			var pids []string
			if !harness.Wait(func() bool {
				pids = drmHolders(t.drm)
				return len(pids) == 0
			}, 30*time.Second, 100*time.Millisecond) {
				return fmt.Errorf("%s: the processes %s keep the DRM nodes open after the run", j.Name, strings.Join(pids, ", "))
			}
			// A run during which the GPU faulted or reset is not a result,
			// even when its program finished.
			host, found := kernelLogSince(mark)
			if !found {
				return fmt.Errorf("%s: the host's kernel log lost the mark before the run", j.Name)
			}
			faults := gpuFaults(host, s.device)
			if t.guest != nil {
				guest := t.guest.Output("dmesg && echo dmesg-done", 10*time.Second)
				if !strings.Contains(guest, "dmesg-done") {
					return fmt.Errorf("%s: the guest did not print its kernel log", j.Name)
				}
				faults = append(faults, gpuFaults(strings.Split(guest, "\n"), s.device)...)
			}
			out, _ := os.ReadFile(log)
			faults = append(faults, gpuFaults(strings.Split(string(out), "\n"), s.device)...)
			if len(faults) > 0 {
				return fmt.Errorf("%s: the GPU faulted during the run, %q, see %s", j.Name, faults[0], log)
			}
			// A command or ccmd that the guest failed can leave a program
			// finishing without the work it submitted, and Mesa does not
			// always learn of it.
			if t.guest != nil {
				counters := t.guest.Counters()
				for _, k := range []string{"invalid_commands", "async_errors"} {
					if n := counters[k] - counters0[k]; n != 0 {
						return fmt.Errorf("%s: the guest's %s rose by %d during the run, see %s", j.Name, k, n, t.guest.Path)
					}
				}
			}
			for k, v := range cpu {
				m[k] = v
			}
			if ok {
				m["pkg_w"] = watts
			}
			if t.guest != nil {
				gbusy1, gtotal1 := gpuGuestCPU(t.guest)
				if gtotal1 > gtotal0 && gtotal0 > 0 {
					m["guest_busy"] = float64(gbusy1-gbusy0) / float64(gtotal1-gtotal0)
				}
				for k, v := range bench.DMARates(dma0, gpuGuestDMA(t.guest), elapsed) {
					m[k] = v
				}
				s.memory.SampleGuest(t.guest.Output("cat /proc/meminfo", 10*time.Second))
			}
			fmt.Printf("  %s %d: %s\n", j.Name, rep, bench.Format(j.Job, m))
			s.results.Runs = append(s.results.Runs, bench.Run{Job: j.Name, Target: in.Target, Round: in.Round, Rep: rep, Metrics: m})
		}
	}
	return nil
}

// runProgram runs a program on the application CPUs with the Mesa prefix
// and only the target's DRM nodes, for at most timeout, and writes its
// output to log.
func (s *gpuBenchSuite) runProgram(t *gpuBenchTarget, log string, timeout time.Duration, argv ...string) (string, error) {
	return s.runProgramEnv(t, log, timeout, nil, argv...)
}

// runProgramEnv runs a program as runProgram does, with env added to its
// environment.
func (s *gpuBenchSuite) runProgramEnv(t *gpuBenchTarget, log string, timeout time.Duration, env []string, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	out, err := s.programCommand(ctx, t, env, argv...).CombinedOutput()
	if werr := os.WriteFile(log, out, 0644); werr != nil && err == nil {
		err = werr
	}
	return string(out), err
}

// programCommand returns the command of a program that runs on the
// application CPUs with the Mesa prefix and only the target's DRM nodes, in
// a process group of its own. When ctx ends, the whole group is killed, and
// Wait returns soon after even if a process outside the group keeps the
// output open.
func (s *gpuBenchSuite) programCommand(ctx context.Context, t *gpuBenchTarget, env []string, argv ...string) *exec.Cmd {
	argv = bench.Pin(s.opts.AppCPUs, argv...)
	cmd := isolatedMesaCommand(ctx, s.mesa, t.drm, argv[0], argv[1:]...)
	// Every run compiles its shaders, so that no target starts with the
	// cache that an earlier run filled.
	cmd.Env = append(cmd.Env, "MESA_SHADER_CACHE_DISABLE=true")
	cmd.Env = append(cmd.Env, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// runProgramUntil runs a program as runProgramEnv does, and stops it once a
// line of its output matches re. It returns that line, or an error if the
// program exits or times out first.
func (s *gpuBenchSuite) runProgramUntil(t *gpuBenchTarget, log string, timeout time.Duration, env []string,
	re *regexp.Regexp, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer r.Close()
	cmd := s.programCommand(ctx, t, env, argv...)
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	w.Close()
	if err != nil {
		return "", err
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	var out strings.Builder
	match := ""
	ended := false
read:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				break read
			}
			out.WriteString(l + "\n")
			if re.MatchString(l) {
				match = l
				break read
			}
		case <-ctx.Done():
			ended = true
			break read
		}
	}
	cancel()
	werr := cmd.Wait()
	// The reader stops at the closed pipe, and its last lines go to the log.
	r.Close()
	for l := range lines {
		out.WriteString(l + "\n")
	}
	if err := os.WriteFile(log, []byte(out.String()), 0644); err != nil {
		return "", err
	}
	switch {
	case match != "":
		return match, nil
	case s.ctx.Err() != nil:
		return "", errors.New("stopped by a signal")
	case ended:
		return "", fmt.Errorf("no line matched %q within %v", re, timeout)
	}
	if cmd.ProcessState != nil {
		return "", fmt.Errorf("the program exited before a line matched %q, %v", re, cmd.ProcessState)
	}
	return "", fmt.Errorf("the program exited before a line matched %q: %v", re, werr)
}

var vkSubmitRE = regexp.MustCompile(`(?m)^vk-submit: main: \d+ submissions, mean ([0-9.]+) us, p50 ([0-9.]+) us, p99 ([0-9.]+) us$`)

func gpuBenchSubmit(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error) {
	prog := filepath.Join(harness.RepoRoot(), "build/vk-submit")
	out, err := s.runProgram(t, log, 5*time.Minute, prog, drmNode(t.drm, "renderD*"), strconv.Itoa(s.submits))
	if err != nil {
		return nil, err
	}
	m := vkSubmitRE.FindStringSubmatch(out)
	if m == nil {
		return nil, errors.New("vk-submit printed no latencies")
	}
	r := map[string]float64{}
	for i, k := range []string{"mean_us", "p50_us", "p99_us"} {
		r[k], _ = strconv.ParseFloat(m[i+1], 64)
	}
	return r, nil
}

// benchScore returns the score that a benchmark's output reports, after
// checking that the output names the driver and reports no lost device or
// error.
func benchScore(out string, re *regexp.Regexp, driver string) (map[string]float64, error) {
	if !strings.Contains(out, driver) {
		return nil, fmt.Errorf("the output does not name %s", driver)
	}
	if strings.Contains(out, "DEVICE_LOST") || strings.Contains(out, "Error:") {
		return nil, errors.New("the output reports an error")
	}
	// A scene that a driver cannot run is left out of the score, which would
	// then average different scenes on different targets.
	if strings.Contains(out, "Unsupported") {
		return nil, errors.New("the output reports an unsupported scene")
	}
	m := re.FindStringSubmatch(out)
	if m == nil {
		return nil, errors.New("the output has no score")
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return map[string]float64{"score": v}, nil
}

func gpuBenchVkmark(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error) {
	out, err := s.runProgram(t, log, 15*time.Minute, "vkmark", "--winsys", "headless", "--size", s.size)
	if err != nil {
		return nil, err
	}
	return benchScore(out, vkmarkScoreRE, "RADV")
}

func gpuBenchGlmark2(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error) {
	// The primary planes of virtio-gpu take only XRGB8888, which an EGL
	// config without alpha renders, and every target uses the same config.
	out, err := s.runProgram(t, log, 20*time.Minute, "glmark2-drm", "--off-screen",
		"--winsys-options", "drm-device="+drmNode(t.drm, "card*"), "--visual-config", "alpha=0")
	if err != nil {
		return nil, err
	}
	m, err := benchScore(out, glmark2ScoreRE, "radeonsi")
	if err != nil {
		return nil, err
	}
	// glmark2-drm renders at the mode of the GPU's connector, which every
	// target must give it.
	size := glmark2SurfaceRE.FindStringSubmatch(out)
	if size == nil {
		return nil, errors.New("the output has no surface size")
	}
	if s.glSurface == "" {
		s.glSurface = size[1]
		s.results.Env["glmark2_surface"] = size[1]
	} else if size[1] != s.glSurface {
		return nil, fmt.Errorf("glmark2 renders at %s, not at the first target's %s", size[1], s.glSurface)
	}
	return m, nil
}

var glmark2SurfaceRE = regexp.MustCompile(`Surface Size:\s+(\d+x\d+)`)

// llamaBench returns the path of llama-bench, which scripts/llama-build.sh
// builds.
func llamaBench() string {
	return filepath.Join(harness.RepoRoot(), "build/llama-build/bin/llama-bench")
}

// llamaSimple returns the path of llama-simple, which scripts/llama-build.sh
// builds.
func llamaSimple() string {
	return filepath.Join(harness.RepoRoot(), "build/llama-build/bin/llama-simple")
}

// aquariumPage returns the path of the WebGL Aquarium, which
// scripts/webgl-fetch.sh downloads.
func aquariumPage() string {
	return filepath.Join(harness.RepoRoot(), "build/webgl-samples/aquarium/aquarium.html")
}

// appThreads returns the number of application CPUs, or 0 without pinning.
func (s *gpuBenchSuite) appThreads() int {
	for _, set := range s.opts.Sets() {
		if set.Name == "app" {
			return len(set.CPUs)
		}
	}
	return 0
}

func gpuBenchLLM(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error) {
	argv := []string{llamaBench(), "-m", s.model, "-p", strconv.Itoa(llmPrompt), "-n", strconv.Itoa(llmGen),
		"-r", strconv.Itoa(llmReps), "-ngl", "99", "-o", "jsonl"}
	if n := s.appThreads(); n > 0 {
		argv = append(argv, "-t", strconv.Itoa(n))
	}
	out, err := s.runProgram(t, log, 15*time.Minute, argv...)
	if err != nil {
		return nil, err
	}
	return parseLlamaBench(out)
}

// llmCheckPrompt is long enough that llama.cpp processes it with the matrix
// multiplications of llama-bench's prompt test rather than those of
// generation, and varied enough that its continuation depends on all of it.
const llmCheckPrompt = "The lighthouse on Carrow Point was built in 1871 from granite quarried " +
	"on the far side of the bay, and for ninety years its lamp burned paraffin. " +
	"The first keeper, Thomas Bell, kept a logbook in which he recorded every ship " +
	"that passed, the direction of the wind at dawn and dusk, and the number of " +
	"herring gulls nesting on the gallery rail. His daughter Margaret took over the " +
	"light in 1903, after a winter storm swept her father from the rocks while he " +
	"was repairing the landing stage. She was the only woman to keep a light on that " +
	"coast, and the harbour board paid her two thirds of a keeper's wage until a " +
	"petition signed by forty fishermen persuaded them otherwise. In 1912 she rowed " +
	"out alone to the schooner Ellen Grey, which had struck the Mare's Teeth in fog, " +
	"and brought back four sailors and a cabin boy. The lamp was electrified in 1961, " +
	"the last keeper left in 1984, and the cottage is now a museum where visitors can " +
	"read the logbooks, climb the hundred and twelve steps to the lantern room, and " +
	"look out over the water toward the reef. On a clear day the outline of the old " +
	"quarry can still be seen across the bay. The museum's most popular exhibit is"

// gpuCheckLLM generates text from a fixed prompt with llama-simple, which
// decodes greedily, and checks that every target generates the text of the
// first. A target that skips work or computes it wrongly generates other
// text.
func gpuCheckLLM(s *gpuBenchSuite, t *gpuBenchTarget, log string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := s.programCommand(ctx, t, nil, llamaSimple(), "-m", s.model, "-n", "32", "-ngl", "99", llmCheckPrompt)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	f, ferr := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0)
	if ferr != nil {
		return ferr
	}
	fmt.Fprintf(f, "\n== llama-simple\n%s%s", stderr.Bytes(), stdout.Bytes())
	if ferr := f.Close(); ferr != nil {
		return ferr
	}
	if err != nil {
		return fmt.Errorf("llama-simple: %v", err)
	}
	// The output starts with the prompt, after the model's start token.
	_, text, found := strings.Cut(stdout.String(), llmCheckPrompt)
	text = strings.TrimSpace(text)
	if !found || text == "" {
		return errors.New("llama-simple printed no text after the prompt")
	}
	if s.llmText == "" {
		s.llmText = text
		s.results.Env["llm_text"] = text
		return nil
	}
	if text != s.llmText {
		return fmt.Errorf("llama-simple generated %q, where the first target generated %q", text, s.llmText)
	}
	return nil
}

// parseLlamaBench returns the tokens per second of the prompt and generation
// tests in llama-bench's JSON lines, after checking that the output names
// RADV.
func parseLlamaBench(out string) (map[string]float64, error) {
	if !strings.Contains(out, "RADV") {
		return nil, errors.New("the output does not name RADV")
	}
	m := map[string]float64{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var r struct {
			NPrompt int     `json:"n_prompt"`
			NGen    int     `json:"n_gen"`
			AvgTS   float64 `json:"avg_ts"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("llama-bench printed a line that is not JSON: %v", err)
		}
		switch {
		case r.NPrompt > 0 && r.NGen == 0:
			m["pp_tps"] = r.AvgTS
		case r.NGen > 0 && r.NPrompt == 0:
			m["tg_tps"] = r.AvgTS
		}
	}
	if len(m) != 2 {
		return nil, errors.New("llama-bench did not report both the prompt and the generation rates")
	}
	return m, nil
}

var (
	// webglLineRE matches the line that webgl-bench.html logs to the
	// console when it finishes or fails.
	webglLineRE   = regexp.MustCompile(`webgl-bench: `)
	webglResultRE = regexp.MustCompile(`webgl-bench: (\d+) frames in ([0-9.]+) s, ([0-9.]+) fps, (\d+x\d+), renderer \[([^\]]*)\]`)
)

// gpuBenchWebGL renders the aquarium in headless Chrome, as the user who ran
// bench-gpu, so that Chrome keeps its sandbox. ANGLE runs on radeonsi, and
// the frame rate is not limited to a display's refresh rate. Chrome logs the
// page's console to its output, and stops once the page logs its result.
func gpuBenchWebGL(s *gpuBenchSuite, t *gpuBenchTarget, log string) (map[string]float64, error) {
	dir, err := os.MkdirTemp("", "bench-gpu-chrome-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	var uid, gid int
	if _, err := fmt.Sscanf(s.user, "%d:%d", &uid, &gid); err != nil {
		return nil, fmt.Errorf("the user %q: %v", s.user, err)
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return nil, err
	}
	// The aquarium renders at -size, since a headless window's frame leaves
	// the page less than the window's size.
	w, h, _ := strings.Cut(s.size, "x")
	aquarium := "file://" + aquariumPage() + "?" + url.Values{"numFish": {strconv.Itoa(s.fish)},
		"canvasWidth": {w}, "canvasHeight": {h}, "fitWindow": {"false"}}.Encode()
	query := url.Values{"page": {aquarium}, "warmup": {strconv.Itoa(webglWarmup)}, "seconds": {strconv.Itoa(webglSeconds)}}
	page := "file://" + filepath.Join(harness.RepoRoot(), "testprogs/webgl-bench.html") + "?" + query.Encode()
	// The limit leaves a minute to load the aquarium before its warmup.
	limit := time.Duration(webglWarmup+webglSeconds+60) * time.Second
	line, err := s.runProgramUntil(t, log, limit, []string{"GPU_USER=" + s.user, "HOME=" + dir}, webglLineRE,
		s.chrome, "--headless=new", "--enable-gpu", "--ignore-gpu-blocklist", "--use-angle=gl-egl",
		"--allow-file-access-from-files", "--disable-gpu-vsync", "--disable-frame-rate-limit",
		"--window-size="+strings.Replace(s.size, "x", ",", 1), "--user-data-dir="+dir, "--no-first-run",
		"--enable-logging=stderr", "--v=0", page)
	if err != nil {
		return nil, err
	}
	m := webglResultRE.FindStringSubmatch(line)
	if m == nil {
		return nil, fmt.Errorf("webgl-bench.html reported no frame rate, %q", line)
	}
	if !strings.Contains(m[5], "radeonsi") {
		return nil, fmt.Errorf("WebGL renders with %s, not radeonsi", m[5])
	}
	if m[4] != s.size {
		return nil, fmt.Errorf("the aquarium is %s, not %s", m[4], s.size)
	}
	fps, _ := strconv.ParseFloat(m[3], 64)
	return map[string]float64{"fps": fps}, nil
}

func cmdBenchGpuSummary(args []string) error {
	fs := newFlags("bench-gpu-summary", `
usage: invirtio-test bench-gpu-summary <output dir>

Print the summary of a bench-gpu run from its results.json.`)
	fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(2)
	}
	r, err := bench.Load(fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Print(r.Summary(gpuBenchJobDefs()))
	return nil
}
