package diskguard

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// StatFor reports capacity available to the manager on a Windows drive.
func StatFor(path string) (FSStat, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return FSStat{}, err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return FSStat{}, err
	}
	st := FSStat{ID: strings.ToUpper(filepath.VolumeName(path))}
	if err := windows.GetDiskFreeSpaceEx(ptr, &st.FreeBytes, &st.TotalBytes, nil); err != nil {
		return FSStat{}, err
	}
	return st, nil
}
