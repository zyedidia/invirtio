package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"

	"invirtio/internal/command"
	"invirtio/internal/record"
)

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	guest := fs.String("guest", "", "the build directory of the guest, with linux and modules.builtin.modinfo")
	initrd := fs.String("initramfs", "", "the guest's initramfs (default <guest>/initramfs/initramfs.cpio)")
	launcher := fs.String("launcher", "", "the launcher (default invirtio-launch next to this program)")
	gpuGuest := fs.String("gpu-guest", "", "the build directory of the guest of GPUs, with linux, modules.builtin.modinfo and initramfs/initramfs.cpio")
	inputGuest := fs.String("input-guest", "", "the build directory of the guest of USB controllers, with linux, modules.builtin.modinfo and initramfs/initramfs.cpio")
	dry := fs.Bool("n", false, "show the commands of each stage without running them")
	yes := fs.Bool("y", false, "run each stage without waiting for Enter")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: invirtio install [-n] [-y] -guest <build dir> [-initramfs <file>] [-launcher <file>] [-gpu-guest <build dir>] [-input-guest <build dir>]\n\nInstall the guest, the launcher and this program, with -gpu-guest the guest\nof GPUs, and with -input-guest the guest of USB controllers. Each stage shows\nits commands and waits for Enter before it runs them. Running guests keep\nthe old guest until they are disabled and enabled again.")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *guest == "" || fs.NArg() != 0 {
		fs.Usage()
		os.Exit(2)
	}
	if !*dry {
		requireRoot()
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	if *initrd == "" {
		*initrd = filepath.Join(*guest, "initramfs", "initramfs.cpio")
	}
	if *launcher == "" {
		*launcher = filepath.Join(filepath.Dir(self), "invirtio-launch")
	}
	files := []struct {
		src, dst string
		mode     os.FileMode
	}{
		{filepath.Join(*guest, "linux"), guestPath, 0755},
		{filepath.Join(*guest, "modules.builtin.modinfo"), modinfoPath, 0644},
		{*initrd, initrdPath, 0644},
		{*launcher, launcherPath, 0755},
		{self, binPath, 0755},
	}
	if *gpuGuest != "" {
		files = append(files, []struct {
			src, dst string
			mode     os.FileMode
		}{
			{filepath.Join(*gpuGuest, "linux"), gpuGuestPath, 0755},
			{filepath.Join(*gpuGuest, "modules.builtin.modinfo"), gpuModinfoPath, 0644},
			{filepath.Join(*gpuGuest, "initramfs", "initramfs.cpio"), gpuInitrdPath, 0644},
		}...)
	}
	if *inputGuest != "" {
		files = append(files, []struct {
			src, dst string
			mode     os.FileMode
		}{
			{filepath.Join(*inputGuest, "linux"), inputGuestPath, 0755},
			{filepath.Join(*inputGuest, "modules.builtin.modinfo"), inputModinfoPath, 0644},
			{filepath.Join(*inputGuest, "initramfs", "initramfs.cpio"), inputInitrdPath, 0644},
		}...)
	}
	copies := []action{mkdirAction(libDir, 0755)}
	for _, f := range files {
		src, err := filepath.Abs(f.src)
		if err != nil {
			return err
		}
		if _, err := os.Stat(src); err != nil {
			return err
		}
		if same, _ := sameFile(src, f.dst); !same {
			copies = append(copies, copyAction(src, f.dst, f.mode))
		}
	}

	var users []action
	if _, err := user.Lookup(guestUser); err != nil {
		users = append(users, cmdAction("useradd", "--system", "--no-create-home",
			"--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin",
			"--user-group", guestUser))
	}

	if err := checkLegacyDevices(); err != nil {
		return err
	}

	stages := []stage{
		{title: "check that the host can run guests", actions: hostChecks()},
		{title: "copy the guest, the launcher and invirtio", actions: copies},
		{title: "add the user " + guestUser + ", which the guests run as", actions: users},
		{title: "remove what earlier versions installed", actions: legacyActions()},
	}
	if err := runStages(stages, *dry, *yes); err != nil {
		return err
	}
	if *dry {
		return nil
	}

	fmt.Println("\nInstalled InvirtIO. Enable a device with: invirtio enable <pci address>")
	devs, err := record.All()
	if err != nil {
		return err
	}
	for _, name := range record.Names(devs) {
		if systemctlState("is-active", record.Unit(name)) == "active" {
			fmt.Printf("The guest of %s runs the old version until it is disabled and enabled again.\n", name)
		}
	}
	return nil
}

// hostChecks checks that the host kernel can run guests. A missing
// virtio_wlan, virtio_input or cgroup v2 hierarchy limits what guests can
// do, and only gives a warning.
func hostChecks() []action {
	return []action{
		{
			show: "ls /sys/kernel/iommu_groups",
			run: func() error {
				groups, _ := os.ReadDir("/sys/kernel/iommu_groups")
				if len(groups) == 0 {
					return errors.New("the host has no IOMMU groups, enable the IOMMU on the kernel command line")
				}
				return nil
			},
		},
		{
			show: showCmd("modprobe", "-n", "-a", "vfio-pci", "vduse", "vdpa", "virtio_vdpa"),
			run: func() error {
				if err := command.Run("modprobe", "-n", "-a", "vfio-pci", "vduse", "vdpa", "virtio_vdpa"); err != nil {
					return fmt.Errorf("the host kernel lacks a module: %v", err)
				}
				return nil
			},
		},
		{
			show: showCmd("modprobe", "-n", "virtio_wlan"),
			run: func() error {
				if err := command.Run("modprobe", "-n", "virtio_wlan"); err != nil {
					warn("the host kernel has no virtio_wlan, so WiFi devices cannot be exported")
				}
				return nil
			},
		},
		{
			show: showCmd("modprobe", "-n", "virtio_input"),
			run: func() error {
				if err := command.Run("modprobe", "-n", "virtio_input"); err != nil {
					warn("the host kernel has no virtio_input, so USB input devices cannot be exported")
				}
				return nil
			},
		},
		{
			show: "command -v vdpa",
			run: func() error {
				if _, err := exec.LookPath("vdpa"); err != nil {
					return errors.New("the vdpa command is missing, install iproute2")
				}
				return nil
			},
		},
		{
			show: "test -e /sys/fs/cgroup/cgroup.controllers",
			run: func() error {
				if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
					warn("the host has no cgroup v2 hierarchy, so the guests' memory is not bounded")
				}
				return nil
			},
		},
	}
}

// copyFile copies through a temporary file and a rename, so that a guest
// that runs the old file keeps it.
func copyFile(src, dst string, mode os.FileMode) error {
	if same, _ := sameFile(src, dst); same {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func sameFile(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(sa, sb), nil
}
