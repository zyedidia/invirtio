package bench

import (
	"path/filepath"
	"strconv"
	"time"

	"invirtio/internal/harness"
)

// A PowerMeter measures the average power of the CPU package from its RAPL
// energy counter.
type PowerMeter struct {
	dir   string
	start time.Time
	uj    int64
}

// raplPackage returns the powercap directory of the first package's RAPL
// domain, or "".
func raplPackage() string {
	dirs, _ := filepath.Glob("/sys/class/powercap/intel-rapl:*")
	for _, d := range dirs {
		if harness.Read(filepath.Join(d, "name")) == "package-0" {
			return d
		}
	}
	return ""
}

func readInt(path string) (int64, bool) {
	v, err := strconv.ParseInt(harness.Read(path), 10, 64)
	return v, err == nil
}

// StartPower starts measuring, and returns nil if the host has no readable
// RAPL package counter.
func StartPower() *PowerMeter {
	dir := raplPackage()
	if dir == "" {
		return nil
	}
	uj, ok := readInt(filepath.Join(dir, "energy_uj"))
	if !ok {
		return nil
	}
	return &PowerMeter{dir: dir, start: time.Now(), uj: uj}
}

// Stop returns the average power in watts since the start, and false if the
// counter could not be read.
func (p *PowerMeter) Stop() (float64, bool) {
	if p == nil {
		return 0, false
	}
	uj, ok := readInt(filepath.Join(p.dir, "energy_uj"))
	if !ok {
		return 0, false
	}
	limit, _ := readInt(filepath.Join(p.dir, "max_energy_range_uj"))
	return Watts(p.uj, uj, limit, time.Since(p.start))
}

// Watts returns the average power between two readings of an energy counter
// in microjoules that wraps at limit, over elapsed.
func Watts(start, end, limit int64, elapsed time.Duration) (float64, bool) {
	if elapsed <= 0 {
		return 0, false
	}
	d := end - start
	if d < 0 {
		if limit <= 0 {
			return 0, false
		}
		d += limit
	}
	return float64(d) / 1e6 / elapsed.Seconds(), true
}
