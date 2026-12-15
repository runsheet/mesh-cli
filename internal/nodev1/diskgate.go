package nodev1

// DiskProbe reads how much free space a path's filesystem has. A
// failed read never gates: the node keeps its last judgement rather
// than guess from an error.
type DiskProbe interface {
	FreeBytes(path string) (uint64, error)
}

// DiskReading is a disk path's free space and percent used, as
// HostProbe last read it (hostprobe_linux.go) — richer than
// DiskProbe's free-bytes-alone reading. Has is false when the path
// could not be read — no path set, or the read failed — never an
// error.
type DiskReading struct {
	FreeBytes   uint64
	PercentUsed float64
	Has         bool
}

// diskGatePath is the path the build cache's own default
// (ReadBuildCacheConfig) reads free space at: BuildCache, else
// WorkRoot.
func (r *Runtime) diskGatePath() string {
	if r.BuildCache != "" {
		return r.BuildCache
	}
	return r.WorkRoot
}
