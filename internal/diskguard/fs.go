package diskguard

// FSStat is a point-in-time capacity snapshot for one filesystem. ID is
// stable across every path mounted on that filesystem, so callers group by
// ID (see Guard.statByFilesystem) rather than by path — usage is measured
// and reclaimed per filesystem, not per store.
type FSStat struct {
	ID         string
	TotalBytes uint64
	FreeBytes  uint64
}
