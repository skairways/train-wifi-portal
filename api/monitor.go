package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// collectHost: температура CPU, нагрузка, память, место на диске.
// В контейнере /proc/loadavg, /proc/meminfo и /sys/class отражают хост.
func collectHost(mediaDir, dbPath string) map[string]any {
	m := map[string]any{"cpus": runtime.NumCPU()}
	if t, ok := cpuTemp(); ok {
		m["cpu_temp_c"] = t
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 3 {
			l1, _ := strconv.ParseFloat(f[0], 64)
			l5, _ := strconv.ParseFloat(f[1], 64)
			l15, _ := strconv.ParseFloat(f[2], 64)
			m["load"] = []float64{l1, l5, l15}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			v, _ := strconv.ParseInt(f[1], 10, 64)
			switch f[0] {
			case "MemTotal:":
				m["mem_total_mb"] = v / 1024
			case "MemAvailable:":
				m["mem_available_mb"] = v / 1024
			}
		}
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			up, _ := strconv.ParseFloat(f[0], 64)
			m["host_uptime_sec"] = int64(up)
		}
	}
	if total, free, ok := diskUsage(mediaDir); ok {
		m["disk_media_total_gb"] = round1(float64(total) / 1e9)
		m["disk_media_free_gb"] = round1(float64(free) / 1e9)
		if total > 0 {
			m["disk_media_free_pct"] = round1(float64(free) * 100 / float64(total))
		}
	}
	if total, free, ok := diskUsage(filepath.Dir(dbPath)); ok {
		m["disk_data_free_gb"] = round1(float64(free) / 1e9)
		_ = total
	}
	return m
}

func diskUsage(p string) (total, free uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return 0, 0, false
	}
	return st.Blocks * uint64(st.Bsize), st.Bavail * uint64(st.Bsize), true
}

func readMilliC(p string) (float64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v / 1000, true
}

// cpuTemp: сначала hwmon (coretemp / k10temp / zenpower / cpu_thermal), затем thermal_zone.
func cpuTemp() (float64, bool) {
	hw, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	for _, h := range hw {
		name, _ := os.ReadFile(filepath.Join(h, "name"))
		switch strings.TrimSpace(string(name)) {
		case "coretemp", "k10temp", "zenpower", "cpu_thermal", "soc_thermal":
			best, found := 0.0, false
			inputs, _ := filepath.Glob(filepath.Join(h, "temp*_input"))
			for _, in := range inputs {
				if v, ok := readMilliC(in); ok && v > best {
					best, found = v, true
				}
			}
			if found {
				return round1(best), true
			}
		}
	}
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
	best, found := 0.0, false
	for _, z := range zones {
		typ, _ := os.ReadFile(filepath.Join(z, "type"))
		t := strings.TrimSpace(string(typ))
		if t == "x86_pkg_temp" || strings.Contains(t, "cpu") || t == "acpitz" {
			if v, ok := readMilliC(filepath.Join(z, "temp")); ok && v > best {
				best, found = v, true
			}
		}
	}
	return round1(best), found
}
