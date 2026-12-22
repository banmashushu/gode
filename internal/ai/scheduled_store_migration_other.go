//go:build !darwin

package ai

func darwinCanonicalPath(string) (string, bool) {
	return "", false
}
