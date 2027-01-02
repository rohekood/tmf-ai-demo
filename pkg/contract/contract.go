// Package contract pins the payloads two services exchange over RabbitMQ to one shared JSON
// fixture each, under testdata/contracts, so that the producer's test and the consumer's test
// are written against the same bytes instead of each against its own mock.
//
// Producer side: build the payload with the real production code and call AssertSameShape. The
// payload must have exactly the keys and JSON types of the fixture.
//
// Consumer side: feed Fixture to the real handler and assert what it did with it (strict-decode it
// into the command struct when the consumer owns every key).
//
// Either side fails when a field is renamed, dropped, added or changes type, which a per-service
// mock cannot notice. How to add a contract: docs/architecture/CONTRACT_TESTS.md.
package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
)

// Dir is the folder of the shared fixtures, found from this source file so that a test can load
// a fixture whatever its own package depth is.
func Dir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata", "contracts")
}

// Fixture returns the bytes of testdata/contracts/<name> and fails the test when it is missing.
func Fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(Dir(), filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("contract fixture %s: %v", name, err)
	}
	return b
}

// Shape flattens a JSON document into its key paths and JSON types ("a.b": "string",
// "list[].id": "number"). Object keys are joined by dots and every array element contributes to
// the same "[]" path, so the shape does not depend on values or on how many elements there are.
func Shape(raw []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("payload is not JSON: %w", err)
	}
	shape := map[string]string{}
	walk("", doc, shape)
	return shape, nil
}

func walk(path string, v any, shape map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if path != "" {
			shape[path] = "object"
		}
		for k, child := range x {
			p := k
			if path != "" {
				p = path + "." + k
			}
			walk(p, child, shape)
		}
	case []any:
		shape[path] = "array"
		for _, child := range x {
			walk(path+"[]", child, shape)
		}
	case string:
		shape[path] = "string"
	case json.Number:
		shape[path] = "number"
	case bool:
		shape[path] = "boolean"
	default:
		shape[path] = "null"
	}
}

// DiffShape compares the shape of got with that of want and describes every difference, sorted:
// a missing key, an unexpected key and a key of another type. No difference means the contract
// holds. The comparison is exact: see DiffShapeOptional for keys a producer may leave out.
func DiffShape(want, got []byte) ([]string, error) {
	return DiffShapeOptional(want, got)
}

// DiffShapeOptional is DiffShape where the key paths in optional (the paths Shape reports, such as
// "orderId" or "history[].reason") may be absent from got or present in got although the fixture
// does not carry them. A listed key that is present in both must still have the fixture's type.
// Use it for a field the producer omits when empty (omitempty): one fixture then pins the message
// whether or not the field is set, instead of one fixture per variant.
//
// An optional key does not stand for the keys below it: list "a" and "a.b" to allow both.
func DiffShapeOptional(want, got []byte, optional ...string) ([]string, error) {
	w, err := Shape(want)
	if err != nil {
		return nil, fmt.Errorf("fixture: %w", err)
	}
	g, err := Shape(got)
	if err != nil {
		return nil, fmt.Errorf("produced: %w", err)
	}
	may := map[string]bool{}
	for _, p := range optional {
		may[p] = true
	}
	var diffs []string
	for path, wt := range w {
		gt, ok := g[path]
		switch {
		case !ok && may[path]:
		case !ok:
			diffs = append(diffs, fmt.Sprintf("missing %s (%s)", path, wt))
		case gt != wt:
			diffs = append(diffs, fmt.Sprintf("%s is %s, the contract says %s", path, gt, wt))
		}
	}
	for path, gt := range g {
		if _, ok := w[path]; !ok && !may[path] {
			diffs = append(diffs, fmt.Sprintf("unexpected %s (%s)", path, gt))
		}
	}
	sort.Strings(diffs)
	return diffs, nil
}

// AssertSameShape fails the test unless produced (raw JSON, or any value that marshals to JSON)
// has exactly the keys and JSON types of the fixture.
func AssertSameShape(t testing.TB, fixtureName string, produced any) {
	t.Helper()
	AssertSameShapeOptional(t, fixtureName, produced)
}

// AssertSameShapeOptional is AssertSameShape where the key paths in optional may be absent from the
// produced payload (see DiffShapeOptional).
func AssertSameShapeOptional(t testing.TB, fixtureName string, produced any, optional ...string) {
	t.Helper()
	got, ok := produced.([]byte)
	if !ok {
		var err error
		if got, err = json.Marshal(produced); err != nil {
			t.Fatalf("marshal produced payload: %v", err)
		}
	}
	diffs, err := DiffShapeOptional(Fixture(t, fixtureName), got, optional...)
	if err != nil {
		t.Fatalf("%s: %v", fixtureName, err)
	}
	for _, d := range diffs {
		t.Errorf("payload drifted from contract %s: %s", fixtureName, d)
	}
}
