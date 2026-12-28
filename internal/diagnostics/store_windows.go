package diagnostics

import (
	"context"
	"errors"
)

// Failure reports require private filesystem permissions. The Windows
// foreground build does not enable persistence.
func (*Store) Save(context.Context, Record, ...string) (string, error) {
	return "", errors.ErrUnsupported
}
