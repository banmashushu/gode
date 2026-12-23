package gogen

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestScanInterfaceCandidates_AllKindsAndCoords(t *testing.T) {
	src := []byte(`package demo

import "io"

type Reader interface {
	io.Closer
	Read(p []byte) (int, error)
	Flush() error
}

type Alias = Reader

type (
	Server struct {
		Addr string
	}
	Status      int
	HandlerFunc func(string) error
	Store[T any] interface {
		~int | ~string
		Get(id string) (T, error)
	}
	Repo[K comparable, V any] struct{}
)

func Helper() {}

func (s *Server) Read(p []byte) (int, error) { return 0, nil }
func (s Server) Flush() error                { return nil }
func (*Server) Close() error                 { return nil }
func (r *Repo[K, V]) Get(id K) (V, error)    { var z V; return z, nil }
`)

	got := ScanInterfaceCandidates(src)

	type wantItem struct {
		kind  IfaceCandidateKind
		name  string
		owner string
	}
	want := []wantItem{
		{CandidateInterface, "Reader", ""},
		{CandidateInterfaceMethod, "Read", "Reader"},
		{CandidateInterfaceMethod, "Flush", "Reader"},
		{CandidateConcreteType, "Server", ""},
		{CandidateConcreteType, "Status", ""},
		{CandidateConcreteType, "HandlerFunc", ""},
		{CandidateInterface, "Store", ""},
		{CandidateInterfaceMethod, "Get", "Store"},
		{CandidateConcreteType, "Repo", ""},
		{CandidateMethod, "Read", "Server"},
		{CandidateMethod, "Flush", "Server"},
		{CandidateMethod, "Close", "Server"},
		{CandidateMethod, "Get", "Repo"},
	}

	if len(got) != len(want) {
		t.Fatalf("ScanInterfaceCandidates() returned %d candidates, want %d:\n%#v", len(got), len(want), got)
	}

	lines := strings.Split(string(src), "\n")
	for i, w := range want {
		c := got[i]
		if c.Kind != w.kind || c.Name != w.name || c.OwnerName != w.owner {
			t.Errorf("candidate[%d] = {%s %q owner=%q}, want {%s %q owner=%q}",
				i, c.Kind, c.Name, c.OwnerName, w.kind, w.name, w.owner)
		}
		if c.Offset < 0 || c.Offset+len(c.Name) > len(src) {
			t.Fatalf("candidate[%d] offset out of bounds: %d", i, c.Offset)
		}
		if actual := string(src[c.Offset : c.Offset+len(c.Name)]); actual != c.Name {
			t.Errorf("candidate[%d] src[Offset:] = %q, want %q", i, actual, c.Name)
		}
		if c.Line0 < 0 || c.Line0 >= len(lines) {
			t.Fatalf("candidate[%d] line0 out of bounds: %d", i, c.Line0)
		}
		line := lines[c.Line0]
		if c.Col0 < 0 || c.Col0+len(c.Name) > len(line) || line[c.Col0:c.Col0+len(c.Name)] != c.Name {
			t.Errorf("candidate[%d] line[%d][%d:] = %q, want prefix %q", i, c.Line0, c.Col0, line, c.Name)
		}
		if i > 0 {
			prev := got[i-1]
			if c.Line0 < prev.Line0 || (c.Line0 == prev.Line0 && c.Col0 < prev.Col0) {
				t.Errorf("candidates not sorted at %d: prev=(%d,%d) cur=(%d,%d)",
					i, prev.Line0, prev.Col0, c.Line0, c.Col0)
			}
		}
	}
}

func TestScanInterfaceCandidates_PartialSyntaxErrorAndEmpty(t *testing.T) {
	if got := ScanInterfaceCandidates(nil); len(got) != 0 {
		t.Fatalf("nil src returned %v, want empty", got)
	}
	if got := ScanInterfaceCandidates([]byte("not valid go")); len(got) != 0 {
		t.Fatalf("garbage src returned %v, want empty", got)
	}

	partial := []byte(`package broken

type Service interface {
	Run() error
}

type Impl struct{}

func (i *Impl) Run() error {
	x := 
}
`)
	got := ScanInterfaceCandidates(partial)
	if len(got) < 4 {
		t.Fatalf("expected partial AST candidates despite syntax error, got %#v", got)
	}
	if got[0].Kind != CandidateInterface || got[0].Name != "Service" {
		t.Errorf("got[0] = %#v, want interface Service", got[0])
	}
	if got[1].Kind != CandidateInterfaceMethod || got[1].Name != "Run" || got[1].OwnerName != "Service" {
		t.Errorf("got[1] = %#v, want interface_method Run on Service", got[1])
	}
	if got[2].Kind != CandidateConcreteType || got[2].Name != "Impl" {
		t.Errorf("got[2] = %#v, want concrete_type Impl", got[2])
	}
	if got[3].Kind != CandidateMethod || got[3].Name != "Run" || got[3].OwnerName != "Impl" {
		t.Errorf("got[3] = %#v, want method Run on Impl", got[3])
	}
}

func generate500LineGoFile() []byte {
	var b strings.Builder
	b.WriteString("package benchpkg\n\n")
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&b, "type Iface%d interface {\n", i)
		fmt.Fprintf(&b, "\tDo%d(x int) error\n", i)
		fmt.Fprintf(&b, "\tClose%d() error\n", i)
		b.WriteString("}\n\n")
		fmt.Fprintf(&b, "type Struct%d struct {\n", i)
		fmt.Fprintf(&b, "\tID   int\n\tName string\n\tFlag bool\n")
		b.WriteString("}\n\n")
		fmt.Fprintf(&b, "func (s *Struct%d) Do%d(x int) error {\n", i, i)
		b.WriteString("\tif x < 0 {\n\t\treturn nil\n\t}\n\treturn nil\n}\n\n")
		fmt.Fprintf(&b, "func (s *Struct%d) Close%d() error {\n\treturn nil\n}\n\n", i, i)
	}
	return []byte(b.String())
}

func TestScanInterfaceCandidates_500LinesPerformance(t *testing.T) {
	src := generate500LineGoFile()
	lineCount := strings.Count(string(src), "\n")
	if lineCount < 500 {
		t.Fatalf("expected >= 500 lines, got %d", lineCount)
	}

	got := ScanInterfaceCandidates(src)
	// 25 * (1 iface + 2 iface methods + 1 concrete + 2 methods) = 150
	if len(got) != 150 {
		t.Fatalf("expected 150 candidates, got %d", len(got))
	}

	// Take the fastest run: the average also measures whatever else the machine
	// is doing. A scan takes about 0.15ms on Apple silicon, and averaged 6ms under
	// -race on a busy Intel CI machine.
	best := time.Duration(math.MaxInt64)
	for range 50 {
		start := time.Now()
		_ = ScanInterfaceCandidates(src)
		best = min(best, time.Since(start))
	}
	t.Logf("ScanInterfaceCandidates (%d lines): best %v per scan", lineCount, best)
	if best > 20*time.Millisecond {
		t.Errorf("ScanInterfaceCandidates too slow: best %v on %d lines", best, lineCount)
	}
}

func BenchmarkScanInterfaceCandidates_500Lines(b *testing.B) {
	src := generate500LineGoFile()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ScanInterfaceCandidates(src)
	}
}
