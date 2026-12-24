package audit

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// fill sets every field to something other than its zero value.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint32:
		v.SetUint(7)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				fill(v.Field(i))
			}
		}
	}
}

// JSONEntry must carry every field of Entry, under the lowerCamelCase form of
// its name in the log file.
func TestJSONEntryMirrorsEntry(t *testing.T) {
	var e Entry
	fill(reflect.ValueOf(&e).Elem())
	e.Timestamp = e.Timestamp.AddDate(2026, 0, 0)
	keys := func(v any) map[string]any {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	var camel func(m map[string]any) map[string]any
	camel = func(m map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			parts := strings.Split(k, "_")
			for i := 1; i < len(parts); i++ {
				parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
			}
			if nested, ok := v.(map[string]any); ok {
				v = camel(nested)
			}
			out[strings.Join(parts, "")] = v
		}
		return out
	}
	if want, got := camel(keys(e)), keys(toJSONEntry(e)); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	// Unset optional fields are null, not missing.
	got := keys(toJSONEntry(Entry{}))
	if len(got) != reflect.TypeFor[Entry]().NumField() || got["pvName"] != nil || got["policy"] != nil {
		t.Errorf("zero entry: %v", got)
	}
}

func TestWriteJSONWithInvalidUTF8(t *testing.T) {
	var b bytes.Buffer
	if err := WriteJSON(&b, []Entry{{Path: "/export/a\xff\x1b"}}); err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(b.Bytes()) || !json.Valid(b.Bytes()) || bytes.ContainsRune(b.Bytes(), 0x1b) {
		t.Errorf("out = %q", b.String())
	}
}

// Actions is what --action accepts; a new constant has to be added to it.
func TestActionsListsEveryConstant(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "entry.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var constants []Action
	ast.Inspect(f, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok {
			if id, ok := spec.Type.(*ast.Ident); ok && id.Name == "Action" && len(spec.Values) == 1 {
				value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				constants = append(constants, Action(value))
			}
		}
		return true
	})
	if !slices.Equal(constants, Actions) {
		t.Errorf("Actions = %v, constants = %v", Actions, constants)
	}
}
