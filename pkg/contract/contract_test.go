package contract_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"tmf/pkg/contract"
)

const base = `{"id":"a","n":1.5,"ok":true,"none":null,"o":{"k":"v"},"l":[{"x":"1"},{"x":"2","y":3}],"e":[]}`

func TestShape(t *testing.T) {
	s, err := contract.Shape([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"id": "string", "n": "number", "ok": "boolean", "none": "null", "o": "object", "o.k": "string",
		"l": "array", "l[]": "object", "l[].x": "string", "l[].y": "number", "e": "array",
	}
	if len(s) != len(want) {
		t.Fatalf("shape = %v, want %v", s, want)
	}
	for k, v := range want {
		if s[k] != v {
			t.Errorf("%s = %q, want %q", k, s[k], v)
		}
	}
	if _, err := contract.Shape([]byte(`{`)); err == nil {
		t.Error("invalid JSON must be an error")
	}
	if s, err := contract.Shape([]byte(`"x"`)); err != nil || s[""] != "string" {
		t.Errorf("scalar document: %v %v", s, err)
	}
}

// Every kind of drift a producer can introduce must be reported: this is what makes a contract
// test fail when a field is renamed, dropped or retyped on one side only.
func TestDiffShape_DetectsDrift(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"identical values may differ", `{"id":"b","n":2,"ok":false,"none":null,"o":{"k":"w"},"l":[{"x":"1","y":3}],"e":[]}`, ""},
		{"renamed field", strings.Replace(base, `"id"`, `"ident"`, 1), "missing id (string)"},
		{"renamed field is also unexpected", strings.Replace(base, `"id"`, `"ident"`, 1), "unexpected ident (string)"},
		{"dropped field", strings.Replace(base, `"ok":true,`, "", 1), "missing ok (boolean)"},
		{"added field", strings.Replace(base, `"id":"a",`, `"id":"a","extra":1,`, 1), "unexpected extra (number)"},
		{"retyped field", strings.Replace(base, `"n":1.5`, `"n":"1.5"`, 1), "n is string, the contract says number"},
		{"retyped nested field", strings.Replace(base, `"k":"v"`, `"k":["v"]`, 1), "o.k is array, the contract says string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diffs, err := contract.DiffShape([]byte(base), []byte(tc.got))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(diffs) != 0 {
					t.Fatalf("diffs = %v, want none", diffs)
				}
				return
			}
			if !strings.Contains(strings.Join(diffs, "|"), tc.want) {
				t.Errorf("diffs = %v, want %q", diffs, tc.want)
			}
		})
	}
	if _, err := contract.DiffShape([]byte(`{`), []byte(`{}`)); err == nil {
		t.Error("a broken fixture must be an error")
	}
	if _, err := contract.DiffShape([]byte(`{}`), []byte(`{`)); err == nil {
		t.Error("a broken payload must be an error")
	}
}

// recorder is a testing.TB that records instead of failing, to assert on the assertions.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper() {}
func (r *recorder) Errorf(f string, a ...any) {
	r.errs = append(r.errs, fmt.Sprintf(f, a...))
}
func (r *recorder) Fatalf(f string, a ...any) {
	r.errs = append(r.errs, fmt.Sprintf(f, a...))
	runtime.Goexit()
}

// run executes fn on its own goroutine so that a recorded Fatalf stops only fn.
func (r *recorder) run(fn func()) {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	<-done
}

func TestAssertSameShape(t *testing.T) {
	var ok recorder
	ok.run(func() {
		contract.AssertSameShape(&ok, "catalog/offering.created.json", contract.Fixture(t, "catalog/offering.created.json"))
	})
	if len(ok.errs) != 0 {
		t.Fatalf("the fixture must match itself: %v", ok.errs)
	}

	mutated := strings.ReplaceAll(string(contract.Fixture(t, "catalog/offering.created.json")), `"priceType"`, `"type"`)
	var bad recorder
	bad.run(func() { contract.AssertSameShape(&bad, "catalog/offering.created.json", []byte(mutated)) })
	if len(bad.errs) != 2 || !strings.Contains(bad.errs[0]+bad.errs[1], "productOffering.productOfferingPrice[].priceType") {
		t.Errorf("a renamed field must fail the contract, got %v", bad.errs)
	}

	var val recorder
	val.run(func() {
		contract.AssertSameShape(&val, "catalog/offering.created.json", map[string]any{"productOffering": map[string]any{}})
	})
	if len(val.errs) == 0 {
		t.Error("a marshalled value missing keys must fail")
	}

	for name, produced := range map[string]any{"unmarshalable": func() {}, "not json": []byte("{")} {
		var r recorder
		r.run(func() { contract.AssertSameShape(&r, "catalog/offering.created.json", produced) })
		if len(r.errs) != 1 {
			t.Errorf("%s: errs = %v, want one fatal", name, r.errs)
		}
	}

	var missing recorder
	missing.run(func() { contract.Fixture(&missing, "nope.json") })
	if len(missing.errs) != 1 {
		t.Errorf("a missing fixture must be fatal, got %v", missing.errs)
	}
}

func TestFixtureAndDir(t *testing.T) {
	if _, err := os.Stat(filepath.Join(contract.Dir(), "catalog", "offering.created.json")); err != nil {
		t.Fatalf("Dir() does not point at testdata/contracts: %v", err)
	}
	if b := contract.Fixture(t, "catalog/offering.created.json"); len(b) == 0 {
		t.Error("empty fixture")
	}
}
