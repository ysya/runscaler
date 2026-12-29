package pathtrust

import "io/fs"

// Windows ACLs cannot establish Unix UID, GID or hard link guarantees.
func OwnershipOf(fs.FileInfo) (Ownership, bool) { return Ownership{}, false }
