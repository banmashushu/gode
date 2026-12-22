//go:build !darwin

package ai

func canonicalDarwinPath(path string) (string, bool) {
	return path, true
}
