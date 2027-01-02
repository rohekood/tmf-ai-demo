package contract_test

import (
	"encoding/json"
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

// An optional key (an omitempty field) may be absent or present; every other key stays exact, and a
// present optional key still has to keep its type.
func TestDiffShapeOptional(t *testing.T) {
	const want = `{"id":"a","reason":"R","hist":[{"at":"t","why":"w"}]}`
	for _, tc := range []struct {
		name, got string
		optional  []string
		diffs     string
	}{
		{"optional key absent", `{"id":"a","hist":[{"at":"t","why":"w"}]}`, []string{"reason"}, ""},
		{"optional key present", want, []string{"reason"}, ""},
		{"optional key of an array element", `{"id":"a","reason":"R","hist":[{"at":"t"}]}`, []string{"hist[].why"}, ""},
		{"absent without the allowance", `{"id":"a","hist":[{"at":"t","why":"w"}]}`, nil, "missing reason (string)"},
		{"an optional key does not excuse another", `{"hist":[{"at":"t","why":"w"}]}`, []string{"reason"}, "missing id (string)"},
		{"optional key of another type", `{"id":"a","reason":7,"hist":[{"at":"t","why":"w"}]}`, []string{"reason"}, "reason is number, the contract says string"},
		{"optional key the fixture lacks", `{"id":"a","reason":"R","extra":1,"hist":[{"at":"t","why":"w"}]}`, []string{"extra"}, ""},
		{"extra key without the allowance", `{"id":"a","reason":"R","extra":1,"hist":[{"at":"t","why":"w"}]}`, nil, "unexpected extra (number)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diffs, err := contract.DiffShapeOptional([]byte(want), []byte(tc.got), tc.optional...)
			if err != nil {
				t.Fatal(err)
			}
			if tc.diffs == "" && len(diffs) != 0 || tc.diffs != "" && strings.Join(diffs, "|") != tc.diffs {
				t.Errorf("diffs = %v, want %q", diffs, tc.diffs)
			}
		})
	}
}

func TestAssertSameShapeOptional(t *testing.T) {
	const fixture = "catalog/offering.created.json"
	raw := string(contract.Fixture(t, fixture))
	without := strings.Replace(raw, `"priceType"`, `"priceTypeX"`, 1)

	var ok recorder
	ok.run(func() {
		contract.AssertSameShapeOptional(&ok, fixture, []byte(without), "productOffering.productOfferingPrice[].priceTypeX")
	})
	if len(ok.errs) != 0 {
		t.Errorf("the listed keys are optional: %v", ok.errs)
	}
	var bad recorder
	bad.run(func() { contract.AssertSameShapeOptional(&bad, fixture, []byte(without)) })
	if len(bad.errs) != 1 || !strings.Contains(bad.errs[0], "unexpected productOffering.productOfferingPrice[].priceTypeX") {
		t.Errorf("without the allowance the rename must fail, got %v", bad.errs)
	}
}

// What the shape comparison can and cannot see, as documented in CONTRACT_TESTS.md.
func TestShape_Limits(t *testing.T) {
	// An empty array in the fixture pins no element shape: a producer that fills it drifts "unexpected".
	diffs, err := contract.DiffShape([]byte(`{"l":[]}`), []byte(`{"l":[{"a":1}]}`))
	if err != nil || len(diffs) != 2 || diffs[0] != "unexpected l[] (object)" {
		t.Errorf("empty fixture array: %v %v", diffs, err)
	}
	// Elements of one array merge into one shape: a key only some elements carry counts as present.
	diffs, err = contract.DiffShape([]byte(`{"l":[{"a":1,"b":2}]}`), []byte(`{"l":[{"a":1},{"b":2}]}`))
	if err != nil || len(diffs) != 0 {
		t.Errorf("merged array elements: %v %v", diffs, err)
	}
	// encoding/json matches keys case-insensitively, so the consumer's decode cannot see a case-only rename; the shape can.
	var got struct {
		SagaID string `json:"sagaId"`
	}
	if err := json.Unmarshal([]byte(`{"sagaID":"x"}`), &got); err != nil || got.SagaID != "x" {
		t.Fatalf("decode is expected to accept the renamed key: %v %+v", err, got)
	}
	diffs, err = contract.DiffShape([]byte(`{"sagaId":"x"}`), []byte(`{"sagaID":"x"}`))
	if err != nil || len(diffs) != 2 {
		t.Errorf("case-only rename: %v %v", diffs, err)
	}
}
