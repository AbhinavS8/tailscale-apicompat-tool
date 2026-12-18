package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"testing"
)

func TestJSONChanges(t *testing.T) {
	tests := []struct {
		name     string
		old, new string
		want     []string // "!" incompatible, "+" compatible
	}{
		{
			name: "unchanged",
			old:  "type T struct { A int `json:\"a\"` }",
			new:  "type T struct { A int `json:\"a\"` }",
		},
		{
			name: "key renamed by tag",
			old:  "type T struct { A int `json:\"a\"` }",
			new:  "type T struct { A int `json:\"b\"` }",
			want: []string{`!T.a: removed`, `+T.b: added`},
		},
		{
			name: "field added",
			old:  "type T struct { A int }",
			new:  "type T struct { A int; B string }",
			want: []string{`+T.B: added`},
		},
		{
			name: "omitempty added",
			old:  "type T struct { A int `json:\"a\"` }",
			new:  "type T struct { A int `json:\"a,omitempty\"` }",
			want: []string{`!T.a: tag options changed from "" to "omitempty"`},
		},
		{
			name: "option order is irrelevant",
			old:  "type T struct { A int `json:\"a,string,omitempty\"` }",
			new:  "type T struct { A int `json:\"a,omitempty,string\"` }",
		},
		{
			name: "field kind changed",
			old:  "type T struct { A int }",
			new:  "type T struct { A string }",
			want: []string{`!T.A: JSON type changed from number to string`},
		},
		{
			name: "named non-struct kind changed",
			old:  "type V int",
			new:  "type V string",
			want: []string{`!V: JSON type changed from number to string`},
		},
		{
			name: "bytes are a string",
			old:  "type T struct { A []byte }",
			new:  "type T struct { A []int }",
			want: []string{`!T.A: JSON type changed from string to array`},
		},
		{
			name: "pointer is transparent",
			old:  "type T struct { A int }",
			new:  "type T struct { A *int }",
		},
		{
			name: "nested type followed",
			old:  "type T struct { In []inner }; type inner struct { X int }",
			new:  "type T struct { In []inner }; type inner struct { Y int }",
			want: []string{`!inner.X: removed`, `+inner.Y: added`},
		},
		{
			name: "recursive type ends",
			old:  "type T struct { Kids []*T; A int }",
			new:  "type T struct { Kids []*T; A int }",
		},
		{
			name: "ignored fields",
			old:  "type T struct { a int; B int `json:\"-\"` }",
			new:  "type T struct { C int `json:\"-\"` }",
		},
		{
			name: "field moved into embedded struct",
			old:  "type T struct { A int; B int }",
			new:  "type T struct { base; B int }; type base struct { A int }",
		},
		{
			name: "outer field wins over embedded",
			old:  "type T struct { base; A string }; type base struct { A int }",
			new:  "type T struct { base; A string }; type base struct { A bool }",
		},
		{
			name: "custom marshaler added",
			old:  "type T struct { A int }",
			new:  "type T struct { A int }; func (T) MarshalJSON() ([]byte, error) { return nil, nil }",
			want: []string{`!T: custom marshaling methods changed from [] to [MarshalJSON]`},
		},
		{
			name: "pointer-receiver text marshaler on a field type",
			old:  "type T struct { A U }; type U int",
			new:  "type T struct { A U }; type U int; func (*U) UnmarshalText([]byte) error { return nil }",
			want: []string{`!U: custom marshaling methods changed from [] to [UnmarshalText]`},
		},
		{
			name: "both custom: not looked into",
			old:  "type T struct { A int }; func (T) MarshalJSON() ([]byte, error) { return nil, nil }",
			new:  "type T struct { B int }; func (T) MarshalJSON() ([]byte, error) { return nil, nil }",
		},
		{
			name: "struct became map",
			old:  "type T struct { A int }",
			new:  "type T map[string]int",
			want: []string{`!T: JSON type changed from object to object (map)`},
		},
		{
			name: "anonymous struct field",
			old:  "type T struct { In struct{ X int } }",
			new:  "type T struct { In struct{ X string } }",
			want: []string{`!T.In.X: JSON type changed from number to string`},
		},
		{
			name: "slice element change",
			old:  "type T struct { L []int }",
			new:  "type T struct { L []string }",
			want: []string{`!T.L[]: JSON type changed from number to string`},
		},
		{
			name: "type reached twice is reported once",
			old:  "type T struct { A, B inner }; type U struct { C inner }; type inner struct { X int }",
			new:  "type T struct { A, B inner }; type U struct { C inner }; type inner struct { X bool }",
			want: []string{`!inner.X: JSON type changed from number to boolean`},
		},
		{
			name: "unexported types skipped",
			old:  "type t struct { A int }",
			new:  "type t struct { B int }",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, c := range jsonChanges(typeCheck(t, tt.old), typeCheck(t, tt.new)).Changes {
				mark := "!"
				if c.Compatible {
					mark = "+"
				}
				got = append(got, mark+c.Message)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("jsonChanges:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func typeCheck(t *testing.T, src string) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", "package p\n"+src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("example.com/p", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}
