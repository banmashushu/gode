//go:build !darwin && !linux

package ai

import "context"

func runMCPCommandWithPTY(_ context.Context, _ []string, _ string, _ []string) (int, string, error, bool) {
	return 0, "", nil, false
}
