package main

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Health is a device's telemetry: total and usage of each resource.
type Health struct {
	Brand   string `json:"brand"`
	Model   string `json:"model"`
	Android string `json:"android"`
	SDK     int    `json:"sdk"`
	Abis    string `json:"abis,omitempty"` // ro.product.cpu.abilist: "arm64-v8a,armeabi-v7a,armeabi"

	SoC        string  `json:"soc"`        // e.g. "Snapdragon 845", "MediaTek MT6855"
	CPUCores   int     `json:"cpuCores"`   // cores
	CPUMaxMHz  int     `json:"cpuMaxMhz"`  // max frequency of the fastest core
	CPUUsedPct float64 `json:"cpuUsedPct"` // average usage since the last reading; -1 = no sample yet
	// performance and efficiency cores (big.LITTLE) and estimated equivalent vCPU:
	// each core weighs its capacity relative to the largest core (kernel cpu_capacity)
	CPUPerfCores int     `json:"cpuPerfCores"`
	CPUEffCores  int     `json:"cpuEffCores"`
	VCPUEquiv    float64 `json:"vcpuEquiv"`
	VCPUMethod   string  `json:"vcpuMethod"` // "capacidade do kernel" (kernel capacity) or "frequência (estimativa)" (frequency, estimate)

	RAMTotalMB  int `json:"ramTotalMb"`
	RAMUsedMB   int `json:"ramUsedMb"` // total - available
	SwapTotalMB int `json:"swapTotalMb"`
	SwapUsedMB  int `json:"swapUsedMb"`
	// Android thermal status (PowerManager.THERMAL_STATUS_*): 0 none, 1 light, 2 moderate
	// (already throttles the processor), 3 severe, 4 critical... -1 = not reported
	ThermalStatus int `json:"thermalStatus"`

	StorageTotalGB float64 `json:"storageTotalGb"`
	StorageUsedGB  float64 `json:"storageUsedGb"`

	BatteryPct     int     `json:"batteryPct"`
	BatteryTemp    float64 `json:"batteryTemp"` // °C
	Charging       bool    `json:"charging"`
	BatteryHealth  string  `json:"batteryHealth"`  // "boa" (good), "superaquecida" (overheated), ...
	BatteryWearPct float64 `json:"batteryWearPct"` // current / factory capacity; 0 = unknown
	VoltageMV      int     `json:"voltageMv"`

	ScreenW   int   `json:"screenW"`
	ScreenH   int   `json:"screenH"`
	Awake     bool  `json:"awake"`
	Locked    bool  `json:"locked"` // lock screen visible
	UptimeSec int   `json:"uptimeSec"`
	CheckedAt int64 `json:"checkedAt"`
}

// Each line comes out as key=value. A failing command only leaves its own key empty,
// and the final `true` ensures adb does not treat the whole reading as an error.
const healthScript = `echo "model=$(getprop ro.product.model)"
echo "brand=$(getprop ro.product.brand)"
echo "android=$(getprop ro.build.version.release)"
echo "sdk=$(getprop ro.build.version.sdk)"
echo "abis=$(getprop ro.product.cpu.abilist)"
echo "soc=$(getprop ro.soc.model)"
echo "soc_maker=$(getprop ro.soc.manufacturer)"
echo "platform=$(getprop ro.board.platform)"
echo "cores=$(cat /sys/devices/system/cpu/possible 2>/dev/null)"
echo "cpu_max_khz=$(cat /sys/devices/system/cpu/cpu*/cpufreq/cpuinfo_max_freq 2>/dev/null | sort -n | tail -1)"
echo "cpu=$(head -1 /proc/stat)"
echo "caps=$(cat /sys/devices/system/cpu/cpu[0-9]*/cpu_capacity 2>/dev/null | tr '\n' ' ')"
echo "freqs=$(cat /sys/devices/system/cpu/cpu[0-9]*/cpufreq/cpuinfo_max_freq 2>/dev/null | tr '\n' ' ')"
echo "mem=$(grep -E '^(MemTotal|MemAvailable|SwapTotal|SwapFree):' /proc/meminfo | tr -s ' ' | tr '\n' ' ')"
echo "disk=$(df /data 2>/dev/null | tail -1)"
echo "screen=$(wm size 2>/dev/null | tail -1)"
echo "uptime=$(cat /proc/uptime)"
echo "thermal=$(dumpsys thermalservice 2>/dev/null | grep -m1 'Thermal Status:')"
echo "awake=$(dumpsys power 2>/dev/null | grep -m1 mWakefulness=)"
echo "locked=$(dumpsys window 2>/dev/null | grep -m1 mIsShowing=)"
dumpsys battery 2>/dev/null | sed -n 's/^  \([A-Za-z ]*\): \(.*\)$/bat.\1=\2/p'
true`

var batteryHealthNames = map[string]string{
	"1": "desconhecida", "2": "boa", "3": "superaquecida", "4": "morta",
	"5": "sobretensão", "6": "falha", "7": "fria",
}

// previous /proc/stat samples to compute CPU usage between two readings
type cpuSample struct{ total, idle uint64 }

var (
	cpuMu   sync.Mutex
	cpuPrev = map[string]cpuSample{}
)

func (r *Registry) readHealth(ctx context.Context, serial string) (*Health, error) {
	out, err := r.adb.Shell(ctx, serial, healthScript, 10*time.Second)
	if err != nil {
		return nil, err
	}
	kv := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			kv[k] = strings.TrimSpace(v)
		}
	}

	h := &Health{CheckedAt: time.Now().UnixMilli(), CPUUsedPct: -1}
	h.Model = kv["model"]
	h.Brand = kv["brand"]
	h.Android = kv["android"]
	h.SDK = atoi(kv["sdk"])
	h.Abis = kv["abis"]
	h.SoC = socName(kv["soc_maker"], kv["soc"], kv["platform"])
	h.CPUCores = parseCPURange(kv["cores"])
	h.CPUMaxMHz = atoi(kv["cpu_max_khz"]) / 1000
	h.CPUUsedPct = cpuUsage(serial, kv["cpu"])
	h.ThermalStatus = -1
	if _, v, ok := strings.Cut(kv["thermal"], ":"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			h.ThermalStatus = n
		}
	}
	h.CPUPerfCores, h.CPUEffCores, h.VCPUEquiv, h.VCPUMethod = vcpuEstimate(h.CPUCores, kv["caps"], kv["freqs"])

	mem := parseMeminfo(kv["mem"])
	h.RAMTotalMB = mem["MemTotal"] / 1024
	h.RAMUsedMB = (mem["MemTotal"] - mem["MemAvailable"]) / 1024
	h.SwapTotalMB = mem["SwapTotal"] / 1024
	h.SwapUsedMB = (mem["SwapTotal"] - mem["SwapFree"]) / 1024

	// df: Filesystem 1K-blocks Used Available Use% Mounted
	if f := strings.Fields(kv["disk"]); len(f) >= 4 {
		total, _ := strconv.ParseFloat(f[1], 64)
		used, _ := strconv.ParseFloat(f[2], 64)
		h.StorageTotalGB = total / 1024 / 1024
		h.StorageUsedGB = used / 1024 / 1024
	}

	if _, v, ok := strings.Cut(kv["screen"], ":"); ok {
		if w, hh, ok := strings.Cut(strings.TrimSpace(v), "x"); ok {
			h.ScreenW, h.ScreenH = atoi(w), atoi(hh)
		}
	}
	if f := strings.Fields(kv["uptime"]); len(f) > 0 {
		v, _ := strconv.ParseFloat(f[0], 64)
		h.UptimeSec = int(v)
	}
	h.Awake = strings.Contains(kv["awake"], "Awake")
	h.Locked = strings.Contains(kv["locked"], "mIsShowing=true")

	h.BatteryPct = atoi(kv["bat.level"])
	h.BatteryTemp = float64(atoi(kv["bat.temperature"])) / 10
	h.VoltageMV = atoi(kv["bat.voltage"])
	h.Charging = kv["bat.AC powered"] == "true" || kv["bat.USB powered"] == "true" || kv["bat.Wireless powered"] == "true"
	h.BatteryHealth = batteryHealthNames[kv["bat.health"]]
	if full, design := atoi(kv["bat.Full capacity"]), atoi(kv["bat.Full design capacity"]); full > 0 && design > 0 {
		h.BatteryWearPct = float64(full) / float64(design) * 100
	}
	return h, nil
}

func atoi(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
}

// "0-7" → 8; "0-3,6-7" → 6
func parseCPURange(s string) int {
	n := 0
	for _, part := range strings.Split(s, ",") {
		a, b, ok := strings.Cut(strings.TrimSpace(part), "-")
		switch {
		case ok:
			n += atoi(b) - atoi(a) + 1
		case a != "":
			n++
		}
	}
	return n
}

// "MemTotal: 7784048 kB MemAvailable: 4987092 kB ..." → kB per key
func parseMeminfo(s string) map[string]int {
	out := map[string]int{}
	f := strings.Fields(s)
	for i := 0; i+1 < len(f); i++ {
		if k, ok := strings.CutSuffix(f[i], ":"); ok {
			out[k] = atoi(f[i+1])
		}
	}
	return out
}

func socName(maker, model, platform string) string {
	model, _, _ = strings.Cut(model, "/") // "MT6855V/AZA" → "MT6855V"
	if strings.EqualFold(maker, "mediatek") {
		maker = "MediaTek"
	}
	switch {
	case model != "" && maker != "":
		return maker + " " + model
	case model != "":
		return model
	case strings.HasPrefix(platform, "sdm"):
		return "Snapdragon " + strings.TrimPrefix(platform, "sdm")
	case strings.HasPrefix(platform, "sm"):
		return "Snapdragon " + strings.ToUpper(platform)
	case strings.HasPrefix(platform, "mt"):
		return "MediaTek " + strings.ToUpper(platform)
	case strings.HasPrefix(platform, "exynos"):
		return "Exynos " + strings.TrimPrefix(platform, "exynos")
	}
	return platform
}

// CPU usage between this /proc/stat reading and the previous one from the same device
func cpuUsage(serial, line string) float64 {
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return -1
	}
	var total, idle uint64
	for i, v := range f[1:] {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle + iowait
			idle += n
		}
	}
	cpuMu.Lock()
	prev, ok := cpuPrev[serial]
	cpuPrev[serial] = cpuSample{total, idle}
	cpuMu.Unlock()
	if !ok || total <= prev.total {
		return -1
	}
	dt, di := float64(total-prev.total), float64(idle-prev.idle)
	return (1 - di/dt) * 100
}

// effFallbackWeight: weight of an efficiency core when the kernel does not report cpu_capacity.
// Devices that report it fall between 0.29 and 0.50; 0.4 is the middle of that range.
const effFallbackWeight = 0.4

// vcpuEstimate splits performance and efficiency cores and estimates how many "big cores" the CPU
// is worth. It uses cpu_capacity (the same scale the Linux scheduler uses); without it, it
// classifies by max frequency and gives a fixed weight to the efficiency cores.
func vcpuEstimate(cores int, capsRaw, freqsRaw string) (perf, eff int, equiv float64, method string) {
	nums := func(s string) []float64 {
		var out []float64
		for _, f := range strings.Fields(s) {
			if v, err := strconv.ParseFloat(f, 64); err == nil && v > 0 {
				out = append(out, v)
			}
		}
		return out
	}
	maxOf := func(v []float64) float64 {
		m := 0.0
		for _, x := range v {
			m = max(m, x)
		}
		return m
	}
	if caps := nums(capsRaw); len(caps) > 0 && len(caps) == cores {
		top := maxOf(caps)
		for _, c := range caps {
			if c >= 0.75*top {
				perf++
			}
			equiv += c / top
		}
		return perf, cores - perf, equiv, "capacidade do kernel"
	}
	if freqs := nums(freqsRaw); len(freqs) > 0 && len(freqs) == cores {
		top := maxOf(freqs)
		for _, f := range freqs {
			if f >= 0.9*top {
				perf++
				equiv++
			} else {
				equiv += effFallbackWeight
			}
		}
		return perf, cores - perf, equiv, "frequência (estimativa)"
	}
	return 0, 0, float64(cores), "sem dados (1 por núcleo)"
}
