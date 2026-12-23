//go:build race

package engine

import "time"

// The race detector makes scans several times slower, so the real limits cut
// them short on small CI machines. Runs without -race still use the real ones.
func init() {
	astLargeScanBudget = 10 * time.Second
	astCandidateBudget = 10 * time.Second
}
