package nodev1

// MachineReading is one read of the host's load and memory.
type MachineReading struct {
	// Load1 is the 1-minute load average; PerCore divides it by CPUs.
	Load1 float64
	CPUs  int
	// MemAvailable is the kernel's own estimate of memory a new process
	// could use without swapping (/proc/meminfo's MemAvailable).
	MemAvailable uint64

	// CPUSomeAvg10 and CPUSomeAvg60 are /proc/pressure/cpu's `some`
	// line's avg10 and avg60: the share of the last 10 and 60 seconds
	// some task spent stalled on CPU, as a percentage. Meaningful only
	// when HasCPUPressure.
	CPUSomeAvg10, CPUSomeAvg60 float64
	// HasCPUPressure says /proc/pressure/cpu was found and read. False
	// off Linux, or on a kernel built without PSI (no
	// /proc/pressure/cpu) — not an error.
	HasCPUPressure bool

	// MemSomeAvg10 and MemSomeAvg60 are /proc/pressure/memory's `some`
	// line's avg10 and avg60, the same shape as the CPU pressure above.
	// Meaningful only when HasMemPressure.
	MemSomeAvg10, MemSomeAvg60 float64
	// HasMemPressure says /proc/pressure/memory was found and read.
	// False off Linux, or on a kernel built without PSI — not an error.
	HasMemPressure bool

	// PackageTempC is the package thermal zone's reading in degrees
	// Celsius: the max of every zone typed x86_pkg_temp or TCPU, a
	// multi-socket host having one zone per package. Meaningful only
	// when HasTemp.
	PackageTempC float64
	// HasTemp says at least one package thermal zone was found and
	// read. False off Linux, with no /sys/class/thermal, or with no
	// zone of either type — none of that is an error.
	HasTemp bool

	// LeaseDisk and CacheDisk are the free space and percent used at
	// the lease path (where each lease's own job directory lives) and
	// the cache path (the build cache), as HostProbe last read them.
	LeaseDisk, CacheDisk DiskReading
}

// HostProbe reads the host's full MachineReading once — load, memory,
// CPU and memory pressure, package temperature, and the disk reading
// at two paths, leasePath and cachePath. A failed read of one source
// never fails the whole reading: that field comes back zero, its own
// Has flag false, never an error (hostprobe_linux.go,
// hostprobe_other.go). The runtime's once-a-minute monitor (WatchHost,
// runtime.go) is its one caller.
type HostProbe interface {
	Read(leasePath, cachePath string) (MachineReading, error)
}

// PerCore is Load1 divided by CPUs; 0 when CPUs is 0.
func (m MachineReading) PerCore() float64 {
	if m.CPUs <= 0 {
		return 0
	}
	return m.Load1 / float64(m.CPUs)
}
