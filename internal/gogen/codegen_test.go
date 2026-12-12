package gogen

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func assertValidGoFile(t *testing.T, src string) {
	t.Helper()
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, "test.go", src, parser.AllErrors); err != nil {
		t.Fatalf("generated Go code failed to parse: %v\n--- source ---\n%s", err, src)
	}
}

type mapImporter struct {
	base types.Importer
	pkgs map[string]*types.Package
}

func (m *mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m.pkgs[path]; ok {
		return pkg, nil
	}
	return m.base.Import(path)
}

func assertTypeChecksGoPackage(t *testing.T, files map[string]string, extraPkgs map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	baseImp := importer.Default()
	imp := &mapImporter{
		base: baseImp,
		pkgs: make(map[string]*types.Package, len(extraPkgs)),
	}
	for importPath, pkgSrc := range extraPkgs {
		pf, err := parser.ParseFile(fset, importPath+".go", pkgSrc, parser.AllErrors)
		if err != nil {
			t.Fatalf("parse extra package %q: %v\n%s", importPath, err, pkgSrc)
		}
		cfg := types.Config{Importer: imp}
		pkg, err := cfg.Check(importPath, fset, []*ast.File{pf}, nil)
		if err != nil {
			t.Fatalf("type-check extra package %q: %v\n%s", importPath, err, pkgSrc)
		}
		imp.pkgs[importPath] = pkg
	}

	var astFiles []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, parser.AllErrors)
		if err != nil {
			t.Fatalf("parse %s: %v\n--- source ---\n%s", name, err, src)
		}
		astFiles = append(astFiles, f)
	}
	cfg := types.Config{Importer: imp}
	if _, err := cfg.Check("testpkg", fset, astFiles, nil); err != nil {
		var combined strings.Builder
		for name, src := range files {
			combined.WriteString("=== " + name + " ===\n" + src + "\n")
		}
		t.Fatalf("generated Go code failed type-checking: %v\n%s", err, combined.String())
	}
}

func TestInspectStructAtOffset_AndGenerateConstructor(t *testing.T) {
	src := `package model

import "sync"

type User struct {
	sync.Mutex
	UserID int64  ` + "`json:\"user_id\"`" + `
	Type   string ` + "`json:\"type\"`" + `
	Range  int
}
`
	offset := strings.Index(src, "UserID")
	info, ok := InspectStructAtOffset([]byte(src), offset)
	if !ok {
		t.Fatal("InspectStructAtOffset() returned false")
	}
	if info.Name != "User" {
		t.Fatalf("info.Name = %q, want %q", info.Name, "User")
	}
	if len(info.Fields) != 4 {
		t.Fatalf("len(info.Fields) = %d, want 4", len(info.Fields))
	}
	if !info.Fields[0].Embedded || info.Fields[0].Name != "Mutex" {
		t.Errorf("field[0] = %#v, want embedded Mutex", info.Fields[0])
	}
	if info.Fields[1].TagRaw != "`json:\"user_id\"`" {
		t.Errorf("field[1].TagRaw = %q", info.Fields[1].TagRaw)
	}

	// Pointer constructor with selected fields (avoiding Go keywords `type`, `range`).
	code, insOff := GenerateConstructor(*info, []string{"UserID", "Type", "Range"}, true)
	if insOff != info.InsertAfterOffset {
		t.Fatalf("insertOffset = %d, want %d", insOff, info.InsertAfterOffset)
	}
	if !strings.HasPrefix(code, "\n\nfunc NewUser(userId int64, typ string, rng int) *User {") {
		t.Errorf("unexpected constructor header:\n%s", code)
	}
	combined := src[:insOff] + code + src[insOff:]
	assertValidGoFile(t, combined)

	// Value constructor with zero selected fields (non-nil empty slice).
	valCode, _ := GenerateConstructor(*info, []string{}, false)
	if !strings.Contains(valCode, "func NewUser() User {\n\treturn User{}\n}") {
		t.Errorf("unexpected 0-arg value constructor:\n%s", valCode)
	}
	assertValidGoFile(t, src[:insOff]+valCode+src[insOff:])

	// Cursor outside struct returns false.
	if _, ok := InspectStructAtOffset([]byte(src), 0); ok {
		t.Error("expected false at package line")
	}
}

func TestInspectStructAtOffset_GroupedAndGeneric(t *testing.T) {
	src := `package model

type (
	Box[T any] struct {
		Value T
	}
	Other struct{}
)
`
	offset := strings.Index(src, "Value")
	info, ok := InspectStructAtOffset([]byte(src), offset)
	if !ok {
		t.Fatal("InspectStructAtOffset() returned false for grouped generic struct")
	}
	if info.Name != "Box" || info.TypeParams != "[T any]" || info.TypeParamNames != "[T]" {
		t.Fatalf("unexpected generic struct info: %#v", info)
	}

	code, insOff := GenerateConstructor(*info, nil, true)
	if !strings.Contains(code, "func NewBox[T any](value T) *Box[T]") {
		t.Errorf("unexpected generic constructor:\n%s", code)
	}
	// InsertAfterOffset must be AFTER the closing `)` of the `type ( ... )` block.
	combined := src[:insOff] + code + src[insOff:]
	assertValidGoFile(t, combined)
}

func TestInspectFuncAtOffset_AndGenerateTableTest(t *testing.T) {
	src := `package svc

import "context"

func Add(a, b int) int {
	return a + b
}

func (s *Service) Load(ctx context.Context, id int64, tags ...string) ([]string, error) {
	return nil, nil
}

func parseURL(_ context.Context, raw string) (string, error) {
	return raw, nil
}
`

	// 1. Plain function, stdlib assertions.
	fnAdd, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "return a + b"))
	if !ok || fnAdd.Name != "Add" || fnAdd.HasError || len(fnAdd.Params) != 2 {
		t.Fatalf("InspectFuncAtOffset(Add) = %#v, ok=%v", fnAdd, ok)
	}
	codeStd, nameStd, impsStd := GenerateTableTest(*fnAdd, "svc", false)
	if nameStd != "TestAdd" {
		t.Errorf("testFuncName = %q, want TestAdd", nameStd)
	}
	if !slices.Equal(impsStd, []string{"testing"}) {
		t.Errorf("imports = %v, want [testing]", impsStd)
	}
	if !strings.Contains(codeStd, "t.Errorf(") {
		t.Errorf("expected stdlib t.Errorf in:\n%s", codeStd)
	}
	assertValidGoFile(t, codeStd)

	// 2. Pointer receiver method with variadic + slice + error: testify mode.
	fnLoad, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "Load("))
	if !ok || fnLoad.RecvBase != "Service" || !fnLoad.RecvPointer || !fnLoad.HasError {
		t.Fatalf("InspectFuncAtOffset(Load) = %#v, ok=%v", fnLoad, ok)
	}
	codeTestify, nameLoad, impsTestify := GenerateTableTest(*fnLoad, "svc", true)
	if nameLoad != "TestService_Load" {
		t.Errorf("testFuncName = %q, want TestService_Load", nameLoad)
	}
	if !slices.Equal(impsTestify, []string{"testing", "github.com/stretchr/testify/require"}) {
		t.Errorf("imports = %v", impsTestify)
	}
	for _, wantSub := range []string{
		"require.NoError(t, err)",
		"require.Equal(t, tt.want, got)",
		"tags []string",
		"tt.s.Load(tt.ctx, tt.id, tt.tags...)",
		"wantErr bool",
	} {
		if !strings.Contains(collapseSpaces(codeTestify), collapseSpaces(wantSub)) {
			t.Errorf("missing %q in:\n%s", wantSub, codeTestify)
		}
	}
	// Note: generated file references context.Context in struct field; parse works without type-checking.
	assertValidGoFile(t, codeTestify)

	// 3. Stdlib slice return uses reflect.DeepEqual; empty pkgName emits function-only snippet.
	codeSnippet, _, impsReflect := GenerateTableTest(*fnLoad, "", false)
	if !slices.Equal(impsReflect, []string{"testing", "reflect"}) {
		t.Errorf("imports = %v, want [testing reflect]", impsReflect)
	}
	if strings.Contains(codeSnippet, "package ") {
		t.Errorf("empty pkgName should not emit package header:\n%s", codeSnippet)
	}
	if !strings.Contains(codeSnippet, "!reflect.DeepEqual(got, tt.want)") {
		t.Errorf("expected reflect.DeepEqual in:\n%s", codeSnippet)
	}

	// 4. Unexported function with blank `_` parameter.
	fnParse, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "parseURL"))
	if !ok || fnParse.Name != "parseURL" {
		t.Fatalf("InspectFuncAtOffset(parseURL) failed")
	}
	codeParse, nameParse, _ := GenerateTableTest(*fnParse, "svc", false)
	if nameParse != "Test_parseURL" {
		t.Errorf("testFuncName = %q, want Test_parseURL", nameParse)
	}
	if strings.Contains(codeParse, "tt._") {
		t.Errorf("generated invalid blank identifier reference:\n%s", codeParse)
	}
	assertValidGoFile(t, codeParse)
}

func TestApplyStructTags(t *testing.T) {
	src := []byte(`package model

type Base struct{}

type User struct {
	Base
	secret    string
	UserID    int64  // primary key
	HTTPPort  int    ` + "`xml:\"http_port\" json:\"existing\"`" + ` // port
	FirstName, LastName string
}
`)
	info, ok := InspectStructAtOffset(src, strings.Index(string(src), "UserID"))
	if !ok {
		t.Fatal("InspectStructAtOffset failed")
	}

	// Overwrite=false: preserves existing json tag, adds yaml/db/gorm/validate, skips Base and secret.
	out, err := ApplyStructTags(src, *info, StructTagOptions{
		Keys:      []string{"json", "yaml", "db", "gorm", "validate"},
		CaseStyle: "snake",
		OmitZero:  true,
		Overwrite: false,
	})
	if err != nil {
		t.Fatalf("ApplyStructTags(Overwrite=false) err: %v", err)
	}
	got := string(out)
	assertValidGoFile(t, got)

	for _, wantSub := range []string{
		`UserID int64 ` + "`json:\"user_id,omitzero\" yaml:\"user_id\" db:\"user_id\" gorm:\"column:user_id\" validate:\"required\"`" + ` // primary key`,
		`xml:"http_port" json:"existing" yaml:"http_port" db:"http_port" gorm:"column:http_port" validate:"required"`,
		`FirstName string ` + "`json:\"first_name,omitzero\"",
		`LastName  string ` + "`json:\"last_name,omitzero\"",
	} {
		// Compare ignoring extra alignment spaces inserted by gofmt.
		normGot := collapseSpaces(got)
		normWant := collapseSpaces(wantSub)
		if !strings.Contains(normGot, normWant) {
			t.Errorf("missing expected fragment:\n  want: %s\n  got:\n%s", wantSub, got)
		}
	}
	if strings.Contains(got, `secret`) && strings.Contains(got, `json:"secret`) {
		t.Errorf("unexported field `secret` must not be tagged:\n%s", got)
	}
	if strings.Contains(got, `json:"base`) {
		t.Errorf("embedded field `Base` must not be tagged:\n%s", got)
	}

	// Overwrite=true with camelCase + OmitEmpty overwrites `json:"existing"` while preserving `xml:"http_port"`.
	out2, err := ApplyStructTags(src, *info, StructTagOptions{
		Keys:      []string{"json"},
		CaseStyle: "camel",
		OmitEmpty: true,
		Overwrite: true,
	})
	if err != nil {
		t.Fatalf("ApplyStructTags(Overwrite=true) err: %v", err)
	}
	got2 := string(out2)
	assertValidGoFile(t, got2)
	if !strings.Contains(got2, `xml:"http_port" json:"httpPort,omitempty"`) {
		t.Errorf("expected xml preserved & json overwritten with camelCase:\n%s", got2)
	}
	if !strings.Contains(got2, `json:"userId,omitempty"`) {
		t.Errorf("expected userId,omitempty:\n%s", got2)
	}
}

func TestDetectGoModVersion(t *testing.T) {
	tmp := t.TempDir()
	modFile := filepath.Join(tmp, "go.mod")
	if err := os.WriteFile(modFile, []byte("module example.com/app\n\ngo 1.24.3 // latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(tmp, "internal", "pkg")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(nested, "user.go")
	if err := os.WriteFile(srcFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	maj, min := DetectGoModVersion(nested)
	if maj != 1 || min != 24 {
		t.Errorf("DetectGoModVersion(nested) = (%d, %d), want (1, 24)", maj, min)
	}

	maj2, min2 := DetectGoModVersion(srcFile)
	if maj2 != 1 || min2 != 24 {
		t.Errorf("DetectGoModVersion(srcFile) = (%d, %d), want (1, 24)", maj2, min2)
	}

	// Directory with no go.mod anywhere inside a separate temp dir.
	// Note: /tmp itself won't have go.mod; also test empty dir argument.
	if a, b := DetectGoModVersion(""); a != 0 || b != 0 {
		t.Errorf("DetectGoModVersion(\"\") = (%d, %d), want (0, 0)", a, b)
	}
}

func TestInterfaceStubHelpers(t *testing.T) {
	if got := BuildInterfaceAssertionLine("Server", "http.Handler"); got != "var _ http.Handler = (*Server)(nil)" {
		t.Errorf("BuildInterfaceAssertionLine = %q", got)
	}
	if got := BuildInterfaceAssertionLine("*Server", "io.Reader"); got != "var _ io.Reader = (*Server)(nil)" {
		t.Errorf("BuildInterfaceAssertionLine(*Server) = %q", got)
	}

	ifaceSrc := []byte(`package iox

type Reader interface {
	Read(p []byte) (n int, err error)
}

type Closer interface {
	Close() error
}

type ReadCloser interface {
	Reader
	Closer
	Reset()
}
`)
	methods := ExtractInterfaceMethods(ifaceSrc, "ReadCloser")
	if len(methods) != 3 {
		t.Fatalf("ExtractInterfaceMethods(ReadCloser) got %d methods: %#v", len(methods), methods)
	}
	if methods[0].Name != "Read" || methods[0].Params != "p []byte" || methods[0].Results != "(n int, err error)" {
		t.Errorf("methods[0] = %#v", methods[0])
	}
	if methods[1].Name != "Close" || methods[1].Params != "" || methods[1].Results != "error" {
		t.Errorf("methods[1] = %#v", methods[1])
	}
	if methods[2].Name != "Reset" || methods[2].Params != "" || methods[2].Results != "" {
		t.Errorf("methods[2] = %#v", methods[2])
	}

	stubs := GenerateMethodStubs("", "BufStream", true, methods)
	for _, want := range []string{
		"func (b *BufStream) Read(p []byte) (n int, err error) {",
		"func (b *BufStream) Close() error {",
		"func (b *BufStream) Reset() {",
		`panic("implement me")`,
	} {
		if !strings.Contains(stubs, want) {
			t.Errorf("missing %q in stubs:\n%s", want, stubs)
		}
	}
	assertValidGoFile(t, "package p\ntype BufStream struct{}\n\n"+stubs)

	valStubs := GenerateMethodStubs("s", "BufStream", false, methods[:1])
	if !strings.Contains(valStubs, "func (s BufStream) Read(") {
		t.Errorf("expected value receiver in:\n%s", valStubs)
	}
}

func TestConvertCase(t *testing.T) {
	tests := []struct {
		in    string
		style string
		want  string
	}{
		{"UserID", "snake", "user_id"},
		{"UserID", "camel", "userId"},
		{"UserID", "pascal", "UserID"},
		{"UserID", "kebab", "user-id"},
		{"HTTPServer", "snake", "http_server"},
		{"HTTPServer", "camel", "httpServer"},
		{"HTTPServer", "pascal", "HTTPServer"},
		{"URLPath", "snake", "url_path"},
		{"URLPath", "camel", "urlPath"},
		{"UserIDs", "snake", "user_ids"},
		{"UserIDs", "camel", "userIds"},
		{"Base64Key", "snake", "base64_key"},
		{"SHA256Hash", "snake", "sha256_hash"},
		{"first_name", "pascal", "FirstName"},
		{"first_name", "camel", "firstName"},
		{"ID", "snake", "id"},
		{"ID", "camel", "id"},
		{"", "snake", ""},
	}
	for _, tc := range tests {
		if got := ConvertCase(tc.in, tc.style); got != tc.want {
			t.Errorf("ConvertCase(%q, %q) = %q, want %q", tc.in, tc.style, got, tc.want)
		}
	}
}

func TestInspectStructFieldRename(t *testing.T) {
	src := `package model

type Account struct {
	UserID    int64  ` + "`json:\"user_id,omitempty\" yaml:\"user-id\" db:\"user_id\" gorm:\"column:user_id\" validate:\"required\"`" + `
	FirstName string ` + "`json:\"firstName,omitzero\"`" + `
	Age       int    ` + "`json:\"age\"`" + `
	HTTPPort  int    ` + "`json:\"HTTPPort,string\"`" + `
	Secret    string ` + "`json:\"-\" yaml:\"-\"`" + `
	OmitOnly  string ` + "`json:\",omitempty\"`" + `
	Plain     string
}
`

	// 1. Multi-key rename preserving options & unrelated tags (validate), while syncing gorm column.
	plan, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "UserID")+2, "AccountID")
	if !ok {
		t.Fatal("expected rename plan for UserID")
	}
	if plan.OldFieldName != "UserID" || plan.NewFieldName != "AccountID" {
		t.Errorf("names = (%q -> %q)", plan.OldFieldName, plan.NewFieldName)
	}
	if !slices.Equal(plan.UpdatedKeys, []string{"json", "yaml", "db", "gorm"}) {
		t.Errorf("UpdatedKeys = %v, want [json yaml db gorm]", plan.UpdatedKeys)
	}
	wantTag := "`json:\"account_id,omitempty\" yaml:\"account-id\" db:\"account_id\" gorm:\"column:account_id\" validate:\"required\"`"
	if plan.NewTag != wantTag {
		t.Errorf("NewTag =\n  %s\nwant:\n  %s", plan.NewTag, wantTag)
	}
	if src[plan.TagStartOffset:plan.TagEndOffset] != plan.OldTag {
		t.Errorf("tag byte range mismatch: got %q, want %q", src[plan.TagStartOffset:plan.TagEndOffset], plan.OldTag)
	}
	patched := src[:plan.TagStartOffset] + plan.NewTag + src[plan.TagEndOffset:]
	assertValidGoFile(t, patched)

	// 2. camelCase with ,omitzero.
	plan2, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "FirstName"), "DisplayName")
	if !ok || plan2.NewTag != "`json:\"displayName,omitzero\"`" {
		t.Errorf("camelCase rename got ok=%v plan=%#v", ok, plan2)
	}

	// 3. PascalCase with ,string.
	plan3, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "HTTPPort"), "HTTPSPort")
	if !ok || plan3.NewTag != "`json:\"HTTPSPort,string\"`" {
		t.Errorf("PascalCase rename got ok=%v plan=%#v", ok, plan3)
	}

	// 4. Single-word tag disambiguated from sibling fields (`FirstName` uses camelCase, `UserID` uses snake_case;
	// check standalone struct with camelCase siblings).
	camelStruct := `package model
type Profile struct {
	FirstName string ` + "`json:\"firstName\"`" + `
	Age       int    ` + "`json:\"age\"`" + `
}
`
	planCamel, ok := InspectStructFieldRename([]byte(camelStruct), strings.Index(camelStruct, "Age"), "UserAge")
	if !ok || planCamel.NewTag != "`json:\"userAge\"`" {
		t.Errorf("sibling-disambiguated camelCase rename got ok=%v plan=%#v", ok, planCamel)
	}

	// 5. Skips `-` tags, empty-name tags (`,omitempty`), untagged fields, and non-field offsets.
	if p, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "Secret"), "NewSecret"); ok {
		t.Errorf("expected `-` tag to be skipped, got %#v", p)
	}
	if p, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "OmitOnly"), "NewOmit"); ok {
		t.Errorf("expected `,omitempty` empty-name tag to be skipped, got %#v", p)
	}
	if p, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "Plain"), "NewPlain"); ok {
		t.Errorf("expected untagged field to return false, got %#v", p)
	}
	if p, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "Account"), "NewAccount"); ok {
		t.Errorf("expected struct type name offset to return false, got %#v", p)
	}
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestGenerateConstructor_CollisionAndShadowingAvoidance(t *testing.T) {
	// 1. Package qualifier shadowing: `HttpClientImpl{config config.Config}`.
	srcPkg := `package netx

import "example.com/config"

type HttpClientImpl struct {
	config config.Config
}
`
	infoPkg, ok := InspectStructAtOffset([]byte(srcPkg), strings.Index(srcPkg, "config config.Config"))
	if !ok {
		t.Fatal("InspectStructAtOffset(HttpClientImpl) failed")
	}
	codePkg, offPkg := GenerateConstructor(*infoPkg, nil, true)
	if strings.Contains(codePkg, "(config config.Config)") {
		t.Fatalf("constructor param shadowed package qualifier config:\n%s", codePkg)
	}
	assertTypeChecksGoPackage(t,
		map[string]string{"client.go": srcPkg[:offPkg] + codePkg + srcPkg[offPkg:]},
		map[string]string{"example.com/config": "package config\ntype Config struct{ Timeout int }\n"},
	)

	// 2. Unexported struct name shadowing: `type client struct { Client *http.Client }`.
	srcUnexp := `package netx

import "net/http"

type client struct {
	Client *http.Client
}
`
	infoUnexp, ok := InspectStructAtOffset([]byte(srcUnexp), strings.Index(srcUnexp, "Client *http.Client"))
	if !ok {
		t.Fatal("InspectStructAtOffset(client) failed")
	}
	codeUnexp, offUnexp := GenerateConstructor(*infoUnexp, nil, true)
	if strings.Contains(codeUnexp, "(client *http.Client)") {
		t.Fatalf("constructor param shadowed unexported struct name client:\n%s", codeUnexp)
	}
	assertTypeChecksGoPackage(t,
		map[string]string{"unexp.go": srcUnexp[:offUnexp] + codeUnexp + srcUnexp[offUnexp:]},
		nil,
	)

	// 3. Generic type parameter shadowing: `type Box[t any] struct { T t }`.
	srcGen := `package box

type Box[t any] struct {
	T t
}
`
	infoGen, ok := InspectStructAtOffset([]byte(srcGen), strings.Index(srcGen, "T t"))
	if !ok {
		t.Fatal("InspectStructAtOffset(Box) failed")
	}
	codeGen, offGen := GenerateConstructor(*infoGen, nil, true)
	if strings.Contains(codeGen, "(t t)") {
		t.Fatalf("constructor param shadowed generic type parameter t:\n%s", codeGen)
	}
	assertTypeChecksGoPackage(t,
		map[string]string{"box.go": srcGen[:offGen] + codeGen + srcGen[offGen:]},
		nil,
	)

	// 4. Predeclared identifiers and stdlib package qualifiers.
	srcPre := `package pre

import "time"

type Entry struct {
	String string
	Error  error
	Len    int
	Cap    int
	Any    any
	True   bool
	Time   time.Duration
}
`
	infoPre, ok := InspectStructAtOffset([]byte(srcPre), strings.Index(srcPre, "String string"))
	if !ok {
		t.Fatal("InspectStructAtOffset(Entry) failed")
	}
	codePre, offPre := GenerateConstructor(*infoPre, nil, true)
	for _, forbidden := range []string{"string string", "error error", "len int", "cap int", "any any", "true bool", "time time.Duration"} {
		if strings.Contains(codePre, forbidden) {
			t.Fatalf("constructor param shadowed %q:\n%s", forbidden, codePre)
		}
	}
	assertTypeChecksGoPackage(t,
		map[string]string{"entry.go": srcPre[:offPre] + codePre + srcPre[offPre:]},
		nil,
	)
}

func TestGenerateMethodStubs_ReceiverCollisionAvoidance(t *testing.T) {
	// 1. Writer implementing WriteTo(w io.Writer) (int64, error): receiver must NOT be `w`.
	writerStubs := GenerateMethodStubs("", "Writer", true, []InterfaceMethodSig{
		{Name: "WriteTo", Params: "w io.Writer", Results: "(int64, error)"},
	})
	if strings.Contains(writerStubs, "func (w *Writer)") {
		t.Fatalf("receiver collided with parameter w:\n%s", writerStubs)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"writer.go": "package p\n\nimport \"io\"\n\ntype Writer struct{}\n\n" + writerStubs + "\n",
	}, nil)

	// 2. Node implementing Read(p []byte) (n int, err error): receiver must NOT be `n`.
	nodeStubs := GenerateMethodStubs("", "Node", true, []InterfaceMethodSig{
		{Name: "Read", Params: "p []byte", Results: "(n int, err error)"},
		{Name: "Close", Params: "", Results: "error"},
	})
	if strings.Contains(nodeStubs, "func (n *Node)") {
		t.Fatalf("receiver collided with named result n:\n%s", nodeStubs)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"node.go": "package p\n\ntype Node struct{}\n\n" + nodeStubs + "\n",
	}, nil)

	// 3. Unexported single-letter type name `type w struct{}`: receiver must NOT shadow type `w`.
	unexpStubs := GenerateMethodStubs("", "w", true, []InterfaceMethodSig{
		{Name: "Close", Params: "", Results: "error"},
	})
	if strings.Contains(unexpStubs, "func (w *w)") {
		t.Fatalf("receiver shadowed type name w:\n%s", unexpStubs)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"unexp.go": "package p\n\ntype w struct{}\n\n" + unexpStubs + "\n",
	}, nil)
}

func TestExtractInterfaceMethodsFromFiles_CrossPackageAndCrossFile(t *testing.T) {
	// 1. Cross-package qualification (e.g. net/http Handler).
	httpSrc := []byte(`package http

import "context"

type Handler interface {
	ServeHTTP(ResponseWriter, *Request)
	WithContext(ctx context.Context, opts ...Option) (*Response, error)
}
`)
	res := ExtractInterfaceMethodsFromFiles(
		[]InterfaceFileSource{{Path: "server.go", Src: httpSrc}},
		"Handler",
		InterfaceExtractOptions{QualifyPkg: "http"},
	)
	if len(res.Methods) != 2 {
		t.Fatalf("expected 2 methods, got %#v", res.Methods)
	}
	if res.Methods[0].Params != "http.ResponseWriter, *http.Request" {
		t.Errorf("ServeHTTP params = %q, want %q", res.Methods[0].Params, "http.ResponseWriter, *http.Request")
	}
	if !res.UsedSelfPkg || !res.MethodUsedSelf["ServeHTTP"] {
		t.Errorf("expected UsedSelfPkg=true for ServeHTTP: %#v", res)
	}
	if res.Methods[1].Params != "ctx context.Context, opts ...http.Option" || res.Methods[1].Results != "(*http.Response, error)" {
		t.Errorf("WithContext = %#v", res.Methods[1])
	}
	if !slices.Equal(res.MethodImports["WithContext"], []string{"context"}) {
		t.Errorf("WithContext imports = %v, want [context]", res.MethodImports["WithContext"])
	}

	// 2. Cross-file embedded interface + qualified embedded interface callback.
	readerFile := []byte(`package store

type Reader interface {
	Read(id ID) (*Record, error)
}
`)
	storeFile := []byte(`package store

import "example.com/base"

type Store interface {
	Reader
	base.Named
	Close() error
}
`)
	resMulti := ExtractInterfaceMethodsFromFiles(
		[]InterfaceFileSource{
			{Path: "store.go", Src: storeFile},
			{Path: "reader.go", Src: readerFile},
		},
		"Store",
		InterfaceExtractOptions{
			QualifyPkg: "store",
			ResolveQualifiedEmbedded: func(importPath, pkgName, ifaceName string) InterfaceExtractResult {
				if importPath == "example.com/base" && ifaceName == "Named" {
					return InterfaceExtractResult{
						Methods: []InterfaceMethodSig{{Name: "Name", Results: "base.Label"}},
						MethodImports: map[string][]string{
							"Name": {"example.com/base"},
						},
					}
				}
				return InterfaceExtractResult{}
			},
		},
	)
	if len(resMulti.Methods) != 3 {
		t.Fatalf("expected 3 methods (Read, Name, Close), got %#v", resMulti.Methods)
	}
	if resMulti.Methods[0].Name != "Read" || resMulti.Methods[0].Params != "id store.ID" || resMulti.Methods[0].Results != "(*store.Record, error)" {
		t.Errorf("Read method mismatch: %#v", resMulti.Methods[0])
	}
	if resMulti.Methods[1].Name != "Name" || resMulti.Methods[1].Results != "base.Label" {
		t.Errorf("Name method mismatch: %#v", resMulti.Methods[1])
	}
	if resMulti.Methods[2].Name != "Close" || resMulti.MethodUsedSelf["Close"] {
		t.Errorf("Close method mismatch or unexpected self-pkg usage: %#v", resMulti.Methods[2])
	}
}

func TestGenerateTableTest_GenericsAndPointerEquality(t *testing.T) {
	src := `package ds

import "io"

type User struct {
	Name string
}

type Stack[T any] struct {
	items []T
}

func (s *Stack[T]) Push(v T) {
	s.items = append(s.items, v)
}

func Sum[T int | float64](a, b T) T {
	return a + b
}

func Trim[S ~string](s S) S {
	return s
}

func First[S ~[]E, E any](s S) E {
	var zero E
	if len(s) == 0 {
		return zero
	}
	return s[0]
}

func ReadAll[R io.Reader](r R) ([]byte, error) {
	return io.ReadAll(r)
}

func FindUser(id int64) (*User, error) {
	return &User{Name: "alice"}, nil
}
`

	// 1. Generic function `Sum[T int | float64](a, b T) T` -> instantiates with int & type-checks!
	fnSum, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "return a + b"))
	if !ok || len(fnSum.TypeParams) != 1 || fnSum.TypeParams[0].Name != "T" {
		t.Fatalf("InspectFuncAtOffset(Sum) = %#v, ok=%v", fnSum, ok)
	}
	sumTest, sumName, sumImps := GenerateTableTest(*fnSum, "ds", false)
	if sumName != "TestSum" {
		t.Errorf("sumName = %q, want TestSum", sumName)
	}
	if !slices.Equal(sumImps, []string{"testing"}) {
		t.Errorf("sumImps = %v, want [testing]", sumImps)
	}
	if !strings.Contains(sumTest, "Sum[int](tt.a, tt.b)") {
		t.Errorf("expected Sum[int](tt.a, tt.b) in:\n%s", sumTest)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"ds.go":      src,
		"ds_test.go": sumTest,
	}, nil)

	// 2. Generic function `Trim[S ~string](s S) S` -> instantiates with string & type-checks!
	fnTrim, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "func Trim"))
	if !ok {
		t.Fatal("InspectFuncAtOffset(Trim) failed")
	}
	trimTest, _, _ := GenerateTableTest(*fnTrim, "ds", false)
	if !strings.Contains(trimTest, "Trim[string](tt.s)") {
		t.Errorf("expected Trim[string](tt.s) in:\n%s", trimTest)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"ds.go":      src,
		"ds_test.go": trimTest,
	}, nil)

	// 3. Generic function with sibling-dependent constraint `First[S ~[]E, E any](s S) E` -> `First[[]int, int]`.
	fnFirst, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "func First"))
	if !ok {
		t.Fatal("InspectFuncAtOffset(First) failed")
	}
	firstTest, _, _ := GenerateTableTest(*fnFirst, "ds", false)
	if !strings.Contains(firstTest, "First[[]int, int](tt.s)") {
		t.Errorf("expected First[[]int, int](tt.s) in:\n%s", firstTest)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"ds.go":      src,
		"ds_test.go": firstTest,
	}, nil)

	// 4. Generic receiver method `func (s *Stack[T]) Push(v T)` -> `*Stack[int]` + `&Stack[int]{}` & type-checks!
	fnPush, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "s.items = append"))
	if !ok || len(fnPush.RecvTypeParams) != 1 || fnPush.RecvTypeParams[0].Name != "T" {
		t.Fatalf("InspectFuncAtOffset(Push) = %#v, ok=%v", fnPush, ok)
	}
	pushTest, pushName, _ := GenerateTableTest(*fnPush, "ds", false)
	if pushName != "TestStack_Push" {
		t.Errorf("pushName = %q, want TestStack_Push", pushName)
	}
	for _, wantSub := range []string{"*Stack[int]", "&Stack[int]{}", "tt.s.Push(tt.v)"} {
		if !strings.Contains(pushTest, wantSub) {
			t.Errorf("missing %q in:\n%s", wantSub, pushTest)
		}
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"ds.go":      src,
		"ds_test.go": pushTest,
	}, nil)

	// 5. Generic method-interface constraint falls back to `any` with a clear TODO comment.
	fnReadAll, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "io.ReadAll"))
	if !ok {
		t.Fatal("InspectFuncAtOffset(ReadAll) failed")
	}
	readAllTest, _, _ := GenerateTableTest(*fnReadAll, "ds", false)
	if !strings.Contains(readAllTest, "TODO") || !strings.Contains(readAllTest, "ReadAll[any](tt.r)") {
		t.Errorf("expected TODO + ReadAll[any] fallback in:\n%s", readAllTest)
	}
	assertValidGoFile(t, readAllTest)

	// 6. Pointer return type uses reflect.DeepEqual (NOT pointer identity `got != tt.want`).
	if isSimpleComparableType("*User") {
		t.Fatal("isSimpleComparableType(\"*User\") = true, want false")
	}
	fnFind, ok := InspectFuncAtOffset([]byte(src), strings.Index(src, "FindUser"))
	if !ok {
		t.Fatal("InspectFuncAtOffset(FindUser) failed")
	}
	findTest, _, findImps := GenerateTableTest(*fnFind, "ds", false)
	if !slices.Equal(findImps, []string{"testing", "reflect"}) {
		t.Errorf("findImps = %v, want [testing reflect]", findImps)
	}
	if !strings.Contains(findTest, "!reflect.DeepEqual(got, tt.want)") {
		t.Errorf("expected reflect.DeepEqual for *User return:\n%s", findTest)
	}
	if strings.Contains(findTest, "got != tt.want") {
		t.Errorf("must not compare *User pointers with !=:\n%s", findTest)
	}
	assertTypeChecksGoPackage(t, map[string]string{
		"ds.go":      src,
		"ds_test.go": findTest,
	}, nil)
}

func TestInspectStructFieldRename_Gorm(t *testing.T) {
	src := `package model

type Account struct {
	UserID       int64  ` + "`gorm:\"column:user_id;primaryKey;not null;type:bigint\" json:\"user_id\"`" + `
	FirstName    string ` + "`gorm:\"primaryKey;column:firstName;index:idx_fn\"`" + `
	Age          int    ` + "`gorm:\"column:age;not null\"`" + `
	LegacyCode   string ` + "`gorm:\"column:custom_legacy_col;not null\"`" + `
	PrimaryOnly  int64  ` + "`gorm:\"primaryKey;autoIncrement\"`" + `
	Ignored      string ` + "`gorm:\"-\"`" + `
	IgnoredAll   string ` + "`gorm:\"-:all\"`" + `
}
`

	// 1. Updates ONLY `column:user_id` while preserving primaryKey, not null, type:bigint.
	p1, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "UserID"), "AccountID")
	if !ok {
		t.Fatal("expected rename plan for UserID")
	}
	want1 := "`gorm:\"column:account_id;primaryKey;not null;type:bigint\" json:\"account_id\"`"
	if p1.NewTag != want1 {
		t.Errorf("NewTag =\n  %s\nwant:\n  %s", p1.NewTag, want1)
	}
	if !slices.Equal(p1.UpdatedKeys, []string{"gorm", "json"}) {
		t.Errorf("UpdatedKeys = %v, want [gorm json]", p1.UpdatedKeys)
	}

	// 2. camelCase column directive in middle of gorm tag preserves surrounding directives.
	p2, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "FirstName"), "DisplayName")
	if !ok || p2.NewTag != "`gorm:\"primaryKey;column:displayName;index:idx_fn\"`" {
		t.Errorf("FirstName rename got ok=%v plan=%#v", ok, p2)
	}

	// 3. Custom column name not matching old field naming style must NOT be modified.
	if p3, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "LegacyCode"), "ModernCode"); ok {
		t.Errorf("custom gorm column name must not be overwritten, got %#v", p3)
	}

	// 4. gorm tag without `column:` directive, or ignored `-` / `-:all`, must NOT be modified.
	if p4, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "PrimaryOnly"), "RecordID"); ok {
		t.Errorf("gorm tag without column directive must not change, got %#v", p4)
	}
	if p5, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "Ignored"), "NewIgnored"); ok {
		t.Errorf("gorm:\"-\" must not change, got %#v", p5)
	}
	if p6, ok := InspectStructFieldRename([]byte(src), strings.Index(src, "IgnoredAll"), "NewIgnoredAll"); ok {
		t.Errorf("gorm:\"-:all\" must not change, got %#v", p6)
	}

	// 5. Single-word gorm column disambiguated via sibling gorm column style.
	camelGorm := `package model
type Profile struct {
	FirstName string ` + "`gorm:\"column:firstName;not null\"`" + `
	Age       int    ` + "`gorm:\"column:age;not null\"`" + `
}
`
	pCamel, ok := InspectStructFieldRename([]byte(camelGorm), strings.Index(camelGorm, "Age"), "UserAge")
	if !ok || pCamel.NewTag != "`gorm:\"column:userAge;not null\"`" {
		t.Errorf("sibling-disambiguated gorm rename got ok=%v plan=%#v", ok, pCamel)
	}
}
