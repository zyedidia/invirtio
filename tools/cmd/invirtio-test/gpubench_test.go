package main

import (
	"strings"
	"testing"
)

func TestVkSubmitRE(t *testing.T) {
	out := "vk-submit: main: AMD Radeon 610M (RADV RAPHAEL_MENDOCINO) on /dev/dri/renderD128\n" +
		"vk-submit: main: 5000 submissions, mean 39.06 us, p50 37.70 us, p99 65.69 us\n"
	m := vkSubmitRE.FindStringSubmatch(out)
	if m == nil || m[1] != "39.06" || m[2] != "37.70" || m[3] != "65.69" {
		t.Errorf("vkSubmitRE = %q", m)
	}
}

func TestBenchScore(t *testing.T) {
	out := "    Device Name:    AMD Radeon 610M (RADV RAPHAEL_MENDOCINO)\n" +
		"[clear] <default>: FPS: 30871 FrameTime: 0.032 ms\n" +
		"                                   vkmark Score: 19060\n"
	if m, err := benchScore(out, vkmarkScoreRE, "RADV"); err != nil || m["score"] != 19060 {
		t.Errorf("benchScore = %v, %v", m, err)
	}
	if _, err := benchScore(out, vkmarkScoreRE, "radeonsi"); err == nil {
		t.Error("benchScore accepts output of another driver")
	}
	if _, err := benchScore(out+"VK_ERROR_DEVICE_LOST\n", vkmarkScoreRE, "RADV"); err == nil {
		t.Error("benchScore accepts a lost device")
	}
}

func TestParseLlamaBench(t *testing.T) {
	out := "ggml_vulkan: 0 = AMD Radeon 610M (RADV RAPHAEL_MENDOCINO) (radv) | uma: 1\n" +
		`{"n_prompt": 512, "n_gen": 0, "avg_ts": 337.54, "stddev_ts": 0.98}` + "\n" +
		`{"n_prompt": 0, "n_gen": 128, "avg_ts": 40.07, "stddev_ts": 0.05}` + "\n"
	m, err := parseLlamaBench(out)
	if err != nil || m["pp_tps"] != 337.54 || m["tg_tps"] != 40.07 {
		t.Errorf("parseLlamaBench = %v, %v", m, err)
	}
	if _, err := parseLlamaBench(strings.ReplaceAll(out, "RADV", "llvmpipe")); err == nil {
		t.Error("parseLlamaBench accepts output without RADV")
	}
	if _, err := parseLlamaBench(strings.SplitAfter(out, "\n")[0] + strings.SplitAfter(out, "\n")[1]); err == nil {
		t.Error("parseLlamaBench accepts output without a generation rate")
	}
}

func TestWebGLResultRE(t *testing.T) {
	out := `[1:2:1204/120000.0:INFO:CONSOLE(52)] "webgl-bench: 1200 frames in 20.004 s, 59.99 fps, 1920x1080, ` +
		`renderer [ANGLE (AMD, AMD Radeon 610M (radeonsi raphael_mendocino ACO), OpenGL ES 3.2)]", source: file:///x (52)`
	m := webglResultRE.FindStringSubmatch(out)
	if m == nil || m[3] != "59.99" || m[4] != "1920x1080" || !strings.Contains(m[5], "radeonsi") {
		t.Errorf("webglResultRE = %q", m)
	}
}

func TestGPUFaults(t *testing.T) {
	lines := []string{
		"amdgpu 0000:01:00.0: [drm] Fence fallback timer expired on ring gfx_0.0.0",
		"AMD-Vi: Event logged [IO_PAGE_FAULT device=0000:05:00.0 domain=0x000e address=0x0]",
		"AMD-Vi: Event logged [IO_PAGE_FAULT device=0000:01:00.0 domain=0x000f address=0x0]",
		"amdgpu: The CS has been rejected, see dmesg for more information (-22).",
		"[drm] Initialized amdgpu 3.64.0 for 0000:01:00.0 on minor 0",
	}
	got := gpuFaults(lines, "0000:01:00.0")
	if len(got) != 3 || got[0] != lines[0] || got[1] != lines[2] || got[2] != lines[3] {
		t.Errorf("gpuFaults = %q", got)
	}
}

func TestShmemHugePolicy(t *testing.T) {
	if p := shmemHugePolicy("always within_size [advise] never deny force"); p != "advise" {
		t.Errorf("shmemHugePolicy = %q", p)
	}
	if p := meminfoField("MemTotal:       30000000 kB\nShmemHugePages:  2048 kB\n", "ShmemHugePages"); p != "2048 kB" {
		t.Errorf("meminfoField = %q", p)
	}
}
