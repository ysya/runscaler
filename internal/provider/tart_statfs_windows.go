package provider

import "errors"

// Tart is unavailable on Windows.
func statfsFreeBytes(string) (uint64, error) { return 0, errors.ErrUnsupported }
