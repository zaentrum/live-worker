// Copied from zaentrum/schemas, files/v1/go/names_test.go, at commit fdaa92d;
// it reads names.json beside it.

package names

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type example struct {
	Case     string
	Op       string
	Table    any
	Value    string
	ValueHex string
	Roots    []string
	Storages map[string]string
	Disk     []struct{ Dir, File, Text, Link, To string }
	Expect   map[string]any
}

// load reads the examples with disk in the place of {disk}.
func load(t *testing.T, disk string) []example {
	raw, err := os.ReadFile("names.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct{ Cases []example }
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(raw), "{disk}", disk)), &file); err != nil {
		t.Fatal(err)
	}
	return file.Cases
}

func table(of any) (Table, error) {
	switch of := of.(type) {
	case string:
		return ParseTable(of)
	case map[string]any:
		places := map[string]string{}
		for volume, place := range of {
			places[volume] = place.(string)
		}
		return NewTable(places)
	}
	return DefaultTable(), nil
}

func TestExamples(t *testing.T) {
	cases := load(t, "{disk}")
	if len(cases) == 0 {
		t.Fatal("no examples")
	}
	for i, c := range cases {
		t.Run(c.Case, func(t *testing.T) {
			var disk string
			if c.Op == "check" {
				var err error
				if disk, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
					t.Fatal(err)
				}
				c = load(t, disk)[i]
			}
			if got := run(t, c, disk); !reflect.DeepEqual(got, c.Expect) {
				t.Errorf("got %v, expected %v", got, c.Expect)
			}
		})
	}
}

func run(t *testing.T, c example, disk string) map[string]any {
	value := c.Value
	if c.ValueHex != "" {
		raw, err := hex.DecodeString(c.ValueHex)
		if err != nil {
			t.Fatal(err)
		}
		value = string(raw)
	}
	if c.Op == "kind" {
		isName, err := IsName(value)
		if err != nil {
			return answer(t, err)
		}
		return map[string]any{"is": map[bool]string{true: "name", false: "path"}[isName]}
	}
	tab, err := table(c.Table)
	if c.Op == "table" {
		if err != nil {
			return map[string]any{"refused": true}
		}
		places := map[string]any{}
		for volume, place := range tab.Places() {
			places[volume] = place
		}
		return map[string]any{"places": places}
	}
	if err != nil {
		t.Fatal(err)
	}
	var result string
	key := "path"
	switch c.Op {
	case "path":
		result, err = tab.Path(value)
	case "name":
		key = "name"
		result, err = tab.Name(value)
	case "check":
		if c.Table == nil { // the default table's two places, below the disk
			tab.places = map[string]string{Media: disk + tab.places[Media]}
			tab.others = disk + tab.others
		}
		build(t, c)
		result, err = tab.Check(value, c.Roots, mark(c.Storages))
	default:
		t.Fatalf("no such op: %q", c.Op)
	}
	if err != nil {
		return answer(t, err)
	}
	return map[string]any{key: result}
}

func answer(t *testing.T, err error) map[string]any {
	var fault *Error
	if !errors.As(err, &fault) {
		t.Fatalf("the system's error: %v", err)
	}
	got := map[string]any{"answer": string(fault.Answer)}
	if fault.Volume != "" {
		got["volume"] = fault.Volume
	}
	return got
}

func build(t *testing.T, c example) {
	for _, e := range c.Disk {
		var err error
		switch {
		case e.Dir != "":
			err = os.MkdirAll(e.Dir, 0o755)
		case e.File != "":
			if err = os.MkdirAll(filepath.Dir(e.File), 0o755); err == nil {
				err = os.WriteFile(e.File, []byte(e.Text), 0o644)
			}
		default:
			if err = os.MkdirAll(filepath.Dir(e.Link), 0o755); err == nil {
				err = os.Symlink(e.To, e.Link)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// mark is the examples' own reading of a mark; a service brings its own.
func mark(storages map[string]string) Mark {
	if storages == nil {
		return nil
	}
	return func(volume, place string) error {
		id, storage := storages[volume]
		if !storage {
			return nil
		}
		raw, err := os.ReadFile(filepath.Join(place, ".storage.json"))
		if err != nil {
			return err
		}
		var said struct{ Storage string }
		if err := json.Unmarshal(raw, &said); err != nil {
			return err
		}
		if said.Storage != id {
			return fmt.Errorf("the mark is of storage %q", said.Storage)
		}
		return nil
	}
}
