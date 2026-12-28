// Package diagnostics stores bounded private failure reports, never health output.
package diagnostics

import (
	"sync"
	"time"

	"github.com/ysya/runscaler/internal/provider"
)

type Record struct {
	Timestamp time.Time `json:"timestamp"`
	ScaleSet  string    `json:"scaleset"`
	Provider  string    `json:"provider"`
	Runner    string    `json:"runner"`
	Instance  string    `json:"instance"`
	Reason    string    `json:"reason"`
	provider.ExitDiagnostics
	Excerpt string `json:"excerpt,omitempty"`
}

type Store struct {
	dir     string
	capture bool
	mu      sync.Mutex
}

func NewStore(dir string, captureLogs bool) *Store { return &Store{dir: dir, capture: captureLogs} }
