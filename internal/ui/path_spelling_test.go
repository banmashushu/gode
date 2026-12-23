package ui

import "testing"

func TestSamePathSpelling(t *testing.T) {
	const slot, disk = `c:\users\me\repo`, `C:\Users\Me\repo`
	if !samePathSpelling("windows", disk, slot) {
		t.Fatal("a lowercased Windows slot key must match its directory")
	}
	if samePathSpelling("windows", disk+"2", slot) {
		t.Fatal("different Windows directories must not match")
	}
	if samePathSpelling("linux", "/w/Repo", "/w/repo") {
		t.Fatal("Unix paths are case-sensitive")
	}
}
