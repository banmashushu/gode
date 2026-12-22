//go:build !darwin

package ai

func darwinCanonicalPath(string) (string, bool) {
	return "", false
}

func canonicalDarwinPath(path string) (string, bool) {
	return path, true
}
