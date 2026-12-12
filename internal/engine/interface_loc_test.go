package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui/editor"
)

func TestIsGoInterfaceSourceLine(t *testing.T) {
	src := strings.Join([]string{
		`package iface`, // 1
		``,              // 2
		`import "io"`,   // 3
		``,              // 4
		`type SingleLine interface { Do() error }`, // 5
		`type EmptyIface interface{}`,              // 6
		``,                                         // 7
		`type MultiLine interface {`,               // 8
		`	// Comment inside interface`,             // 9
		`	io.Closer`,                               // 10
		`	Read(p []byte) (int, error)`,             // 11
		`	Handle(`,                                 // 12
		`		name string,`,                           // 13
		`	) error`,                                 // 14
		`}`,                                        // 15
		``,                                         // 16
		`type Repo[T any] interface {`,             // 17
		`	Find(id string) (T, error)`,              // 18
		`}`,                                        // 19
		``,                                         // 20
		`type MultiLineGeneric[`,                   // 21
		`	K comparable,`,                           // 22
		`	V any,`,                                  // 23
		`] interface {`,                            // 24
		`	Get(K) V`,                                // 25
		`}`,                                        // 26
		``,                                         // 27
		`type (`,                                   // 28
		`	GroupedIface interface {`,                // 29
		`		Run() error`,                            // 30
		`	}`,                                       // 31
		`	GroupedGeneric[T comparable] interface {`, // 32
		`		Has(T) bool`,                      // 33
		`	}`,                                 // 34
		`	GroupedInline interface{ Ping() }`, // 35
		`	GroupedStruct struct { // implements interface Foo`, // 36
		`		Name string ` + "`json:\"interface\"`",             // 37
		`		Data interface{}`,                                  // 38
		`	}`,                                                  // 39
		`)`,                                                   // 40
		``,                                                    // 41
		`type StructWithComment struct { // implements interface Repo`, // 42
		`	Tag string ` + "`yaml:\"interface\"`",                        // 43
		`	Msg string // type Fake interface{}`,                         // 44
		`	Any interface{}`,                                             // 45
		`	CB  interface { OnEvent() }`,                                 // 46
		`}`,                                                            // 47
		``,                                                             // 48
		`/*`,                                                           // 49
		`type CommentedOut interface {`,                                // 50
		`	Fake()`,                                                      // 51
		`}`,                                                            // 52
		`*/`,                                                           // 53
		`const FakeStr = "type Fake interface { Do() }"`, // 54
		`var AnyVar interface{} = nil`,                   // 55
		``,                                               // 56
		`func Use(x interface{}) {`,                      // 57
		`	type localIface interface {`,                   // 58
		`		Exec()`,                                       // 59
		`	}`,                                             // 60
		`	_ = x`,                                         // 61
		`}`,                                              // 62
	}, "\n")

	wantTrue := map[int]bool{
		5:  true, // SingleLine
		6:  true, // EmptyIface
		8:  true, // MultiLine header
		10: true, // embedded io.Closer
		11: true, // Read method
		12: true, // multi-line Handle(
		13: true, // Handle param
		14: true, // Handle return
		17: true, // Repo[T any] interface {
		18: true, // Repo.Find
		21: true, // MultiLineGeneric[
		22: true, // K comparable,
		23: true, // V any,
		24: true, // ] interface {
		25: true, // Get(K) V
		29: true, // GroupedIface interface {
		30: true, // Run() error
		32: true, // GroupedGeneric[T comparable] interface {
		33: true, // Has(T) bool
		35: true, // GroupedInline interface{ Ping() }
		58: true, // localIface interface {
		59: true, // Exec()
	}

	lines := strings.Split(src, "\n")
	for ln := 1; ln <= len(lines); ln++ {
		got := isGoInterfaceSourceLine(src, ln)
		want := wantTrue[ln]
		if got != want {
			t.Errorf("line %d (%q): isGoInterfaceSourceLine = %v, want %v", ln, lines[ln-1], got, want)
		}
	}

	// Out-of-bounds and empty inputs must return false.
	if isGoInterfaceSourceLine(src, 0) || isGoInterfaceSourceLine(src, -1) || isGoInterfaceSourceLine(src, len(lines)+5) {
		t.Errorf("expected out-of-range line numbers to return false")
	}
	if isGoInterfaceSourceLine("", 1) {
		t.Errorf("expected empty source to return false")
	}
}

func TestIsGoInterfaceSourceLineWithSyntaxErrorLaterInFile(t *testing.T) {
	src := strings.Join([]string{
		`package broken`,
		`type (`,
		`	Healthy interface {`,
		`		Work() error`,
		`	}`,
		`	Impl struct { // implements interface Healthy`,
		`	}`,
		`)`,
		`func midEdit( {`,
	}, "\n")

	if !isGoInterfaceSourceLine(src, 3) {
		t.Fatalf("expected grouped interface line 3 to be detected despite later syntax error")
	}
	if !isGoInterfaceSourceLine(src, 4) {
		t.Fatalf("expected grouped interface method line 4 to be detected despite later syntax error")
	}
	if isGoInterfaceSourceLine(src, 6) {
		t.Fatalf("expected struct with interface comment on line 6 NOT to be misclassified")
	}
}

func TestEngineIsGoInterfaceLocationDiskAndOpenDoc(t *testing.T) {
	ws := t.TempDir()
	goFile := filepath.Join(ws, "types.go")
	txtFile := filepath.Join(ws, "notes.txt")

	diskSrc := strings.Join([]string{
		`package demo`,
		`type (`,
		`	Store[T any] interface {`,
		`		Save(v T) error`,
		`	}`,
		`	MemStore struct { // implements interface Store`,
		`		Tag string ` + "`json:\"interface\"`",
		`	}`,
		`)`,
	}, "\n")
	if err := os.WriteFile(goFile, []byte(diskSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(txtFile, []byte("type Fake interface{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// On-disk Go file checks (not yet opened in eng.docs).
	if !eng.isGoInterfaceLocation(goFile, 3) {
		t.Errorf("expected disk grouped generic interface line 3 = true")
	}
	if !eng.isGoInterfaceLocation(goFile, 4) {
		t.Errorf("expected disk interface method line 4 = true")
	}
	if eng.isGoInterfaceLocation(goFile, 6) {
		t.Errorf("expected disk struct with interface comment line 6 = false")
	}
	if eng.isGoInterfaceLocation(goFile, 7) {
		t.Errorf("expected disk struct tag containing interface line 7 = false")
	}
	// Non-.go file must always return false.
	if eng.isGoInterfaceLocation(txtFile, 1) {
		t.Errorf("expected non-.go file to return false")
	}

	// Open in-memory document with unsaved edit converting line 6 to a real interface.
	doc, err := eng.GetOrOpenDocument(goFile)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	newSrc := "package demo\n\ntype LiveIface interface {\n\tPing()\n}\n"
	doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: newSrc})

	if !eng.isGoInterfaceLocation(goFile, 3) {
		t.Errorf("expected open buffer LiveIface line 3 = true")
	}
	if !eng.isGoInterfaceLocation(goFile, 4) {
		t.Errorf("expected open buffer Ping() line 4 = true")
	}
	if eng.isGoInterfaceLocation(goFile, 5) {
		t.Errorf("expected open buffer closing brace line 5 = false")
	}
}
