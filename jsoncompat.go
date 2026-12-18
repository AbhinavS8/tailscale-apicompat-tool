package main

import (
	"fmt"
	"go/types"
	"reflect"
	"sort"
	"strings"

	"golang.org/x/tools/go/types/typeutil"
)

// The JSON check follows the structure of golang.org/x/exp/apidiff:
//
//	jsonChanges   ~ apidiff.Changes: run a differ, collect its messages into a report
//	checkPackage  ~ differ.checkPackage: visit each exported type of the old package
//	check         ~ differ.corr: a type switch that recurses into element types
//	checkNamed    ~ differ.establishCorrespondence: compare each named type once
//	checkStruct   ~ differ.checkCompatibleStruct and checkCompatibleObjectSets
//	jsonMessages  ~ apidiff's messageSet: messages keyed by declaring type and part
//
// Unlike apidiff it compares encodings, not Go types: JSON keys and tag options
// instead of field names, and custom marshalers instead of method sets.

// jsonChange is one difference in how a package's exported types encode as
// JSON. It mirrors apidiff.Change.
type jsonChange struct {
	Message    string
	Compatible bool
}

// jsonReport is the result of jsonChanges. It mirrors apidiff.Report.
type jsonReport struct {
	Changes []jsonChange
}

// marshalMethods are the methods encoding/json (v1 and v2) calls instead of
// encoding a value itself. A type with any of them has a custom wire format.
var marshalMethods = []string{
	"MarshalJSON", "UnmarshalJSON", // json.Marshaler, json.Unmarshaler
	"MarshalJSONTo", "UnmarshalJSONFrom", // encoding/json/v2
	"MarshalText", "UnmarshalText", "AppendText", // encoding.TextMarshaler and friends
}

// jsonChanges reports changes to how the exported types of old and new encode
// as JSON. apidiff doesn't see these: a struct tag can change, or a custom
// marshaler can appear, while the Go API stays compatible. Field types are
// followed recursively, into other packages too, since they are part of the
// encoding. Removed types are left to apidiff.
func jsonChanges(old, new *types.Package) jsonReport {
	d := &jsonDiffer{old: old, new: new, incompatibles: jsonMessages{}, compatibles: jsonMessages{}}
	d.checkPackage()
	var r jsonReport
	for _, m := range d.incompatibles.collect(old) {
		r.Changes = append(r.Changes, jsonChange{Message: m, Compatible: false})
	}
	for _, m := range d.compatibles.collect(old) {
		r.Changes = append(r.Changes, jsonChange{Message: m, Compatible: true})
	}
	return r
}

type jsonDiffer struct {
	old, new *types.Package

	// checked records each old named type already compared, mapped to the new
	// type it was compared with. Like apidiff's correspondMap, it makes each
	// named type checked once and ends recursion through recursive types.
	checked typeutil.Map

	incompatibles jsonMessages
	compatibles   jsonMessages
}

func (d *jsonDiffer) incompatible(obj *types.TypeName, part, format string, args ...any) {
	d.incompatibles.add(obj, part, fmt.Sprintf(format, args...))
}

func (d *jsonDiffer) compatible(obj *types.TypeName, part, format string, args ...any) {
	d.compatibles.add(obj, part, fmt.Sprintf(format, args...))
}

func (d *jsonDiffer) checkPackage() {
	for _, name := range d.old.Scope().Names() {
		oldobj, ok := d.old.Scope().Lookup(name).(*types.TypeName)
		if !ok || !oldobj.Exported() {
			continue
		}
		newobj, ok := d.new.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue // removed or changed kind: apidiff reports it
		}
		d.check(oldobj, "", oldobj.Type(), newobj.Type())
	}
}

// check compares how values of old and new encode. Messages are attributed to
// obj, the nearest enclosing named type, and part, the JSON path inside it
// (like "Peers[].Name").
func (d *jsonDiffer) check(obj *types.TypeName, part string, old, new types.Type) {
	old, new = types.Unalias(old), types.Unalias(new)

	// A pointer encodes as the value it points to (or null).
	if o, ok := old.(*types.Pointer); ok {
		d.check(obj, part, o.Elem(), deref(new))
		return
	}
	new = deref(new)

	if o, ok := old.(*types.Named); ok {
		if d.checkNamed(o, new) {
			return
		}
		// A named type's own changes are reported under its name.
		obj, part = o.Obj(), ""
	}

	om, nm := customMarshaler(old), customMarshaler(new)
	if om != nm {
		d.incompatible(obj, part, "custom marshaling methods changed from [%s] to [%s]", om, nm)
		return
	}
	if om != "" {
		// shortcut: what a custom marshaler writes can't be checked statically;
		// only adding or removing one is reported.
		return
	}

	if ok, nk := jsonKind(old), jsonKind(new); ok != nk {
		d.incompatible(obj, part, "JSON type changed from %s to %s", ok, nk)
		return
	}

	switch o := old.Underlying().(type) {
	case *types.Struct:
		d.checkStruct(obj, part, o, new.Underlying().(*types.Struct))
	case *types.Slice, *types.Array, *types.Map:
		// shortcut: map key types are not compared; int and string keys both
		// encode as JSON strings.
		d.check(obj, part+"[]", elem(old), elem(new))
	}
}

// checkNamed reports whether old was already compared, and records it as
// compared with new otherwise.
func (d *jsonDiffer) checkNamed(old *types.Named, new types.Type) (done bool) {
	if d.checked.At(old) != nil {
		return true
	}
	d.checked.Set(old, new)
	return false
}

// checkStruct compares the JSON objects of two structs key by key, like
// apidiff's checkCompatibleObjectSets does with fields.
func (d *jsonDiffer) checkStruct(obj *types.TypeName, part string, old, new *types.Struct) {
	of, nf := jsonFields(old), jsonFields(new)
	for _, key := range sortedKeys(of) {
		f, ok := nf[key]
		if !ok {
			d.incompatible(obj, dotjoin(part, key), "removed")
			continue
		}
		if of[key].opts != f.opts {
			d.incompatible(obj, dotjoin(part, key), "tag options changed from %q to %q", of[key].opts, f.opts)
		}
		d.check(obj, dotjoin(part, key), of[key].typ, f.typ)
	}
	for _, key := range sortedKeys(nf) {
		if _, ok := of[key]; !ok {
			d.compatible(obj, dotjoin(part, key), "added")
		}
	}
}

// jsonField is one key in a struct's JSON object.
type jsonField struct {
	typ  types.Type
	opts string // sorted tag options, like "omitempty,string"
}

// jsonFields returns the JSON object keys of s, as encoding/json computes
// them: the tag name or the field name, skipping unexported fields and
// json:"-", and flattening untagged embedded structs.
//
// shortcut: on a key conflict an outer field wins, but encoding/json's rule of
// dropping same-depth conflicts is not applied; add it if a stable type ever
// relies on that.
func jsonFields(s *types.Struct) map[string]jsonField {
	fields := make(map[string]jsonField)
	promoted := make(map[string]jsonField)
	for i := range s.NumFields() {
		f := s.Field(i)
		tag := reflect.StructTag(s.Tag(i)).Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Embedded() && name == "" {
			if st, ok := deref(f.Type()).Underlying().(*types.Struct); ok {
				for k, v := range jsonFields(st) {
					promoted[k] = v
				}
				continue
			}
		}
		if !f.Exported() {
			continue
		}
		if name == "" {
			name = f.Name()
		}
		fields[name] = jsonField{typ: f.Type(), opts: sortOpts(opts)}
	}
	for k, v := range promoted {
		if _, ok := fields[k]; !ok {
			fields[k] = v
		}
	}
	return fields
}

// jsonKind returns the kind of JSON value that t encodes to.
func jsonKind(t types.Type) string {
	switch u := deref(t).Underlying().(type) {
	case *types.Basic:
		switch info := u.Info(); {
		case info&types.IsBoolean != 0:
			return "boolean"
		case info&types.IsComplex != 0:
			return "unsupported"
		case info&types.IsNumeric != 0:
			return "number"
		case info&types.IsString != 0:
			return "string"
		}
	case *types.Struct:
		return "object"
	case *types.Map:
		// Also an object, but with free-form keys instead of fixed fields.
		return "object (map)"
	case *types.Slice:
		// []byte encodes as a base64 string, unless its elements marshal
		// themselves.
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Uint8 && customMarshaler(u.Elem()) == "" {
			return "string"
		}
		return "array"
	case *types.Array:
		return "array"
	case *types.Interface:
		return "any"
	}
	return "unsupported"
}

// customMarshaler returns the comma-separated marshalMethods that t has, or
// "" if none. Methods on *T count, since encoding/json uses them for
// addressable values.
func customMarshaler(t types.Type) string {
	if types.IsInterface(t) {
		return ""
	}
	ms := types.NewMethodSet(types.NewPointer(t))
	var found []string
	for _, name := range marshalMethods {
		if ms.Lookup(nil, name) != nil {
			found = append(found, name)
		}
	}
	return strings.Join(found, ",")
}

// jsonMessages holds messages keyed by the named type they belong to and the
// part inside it, like apidiff's messageSet. It is a set, so a type reached by
// two paths is reported once.
type jsonMessages map[jsonMessageKey]bool

type jsonMessageKey struct {
	obj       *types.TypeName
	part, msg string
}

func (m jsonMessages) add(obj *types.TypeName, part, msg string) {
	m[jsonMessageKey{obj, part, msg}] = true
}

// collect returns the messages as sorted "Type.part: msg" lines. Types outside
// root are qualified with their package path.
func (m jsonMessages) collect(root *types.Package) []string {
	var s []string
	for k := range m {
		name := k.obj.Name()
		if k.obj.Pkg() != nil && k.obj.Pkg().Path() != root.Path() {
			name = k.obj.Pkg().Path() + "." + name
		}
		s = append(s, dotjoin(name, k.part)+": "+k.msg)
	}
	sort.Strings(s)
	return s
}

func dotjoin(s1, s2 string) string {
	if s1 == "" {
		return s2
	}
	if s2 == "" {
		return s1
	}
	return s1 + "." + s2
}

func deref(t types.Type) types.Type {
	for {
		p, ok := t.Underlying().(*types.Pointer)
		if !ok {
			return t
		}
		t = p.Elem()
	}
}

func elem(t types.Type) types.Type {
	return t.Underlying().(interface{ Elem() types.Type }).Elem()
}

func sortOpts(opts string) string {
	if opts == "" {
		return ""
	}
	s := strings.Split(opts, ",")
	sort.Strings(s)
	return strings.Trim(strings.Join(s, ","), ",")
}

func sortedKeys(m map[string]jsonField) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
