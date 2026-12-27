package contract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	spec := map[string]any{
		"sagaId": "uuid",
		"amount": map[string]any{"value": "decimal", "currency": "string (EUR)"},
		"n":      "integer",
		"q":      float64(1),
		"r":      "string: a | b",
		"list":   "array (anything)",
		"items":  []any{map[string]any{"type": "string"}},
		"opt?":   "uuid",
		"cfg":    "object (free form)",
	}
	good := `{"sagaId":"x","amount":{"value":1.5,"currency":"EUR"},"n":3,"q":2,"r":"a","list":[1],"cfg":{},"items":[{"type":"t"}]}`
	if err := Validate(spec, []byte(good)); err != nil {
		t.Fatalf("good payload rejected: %v", err)
	}
	if err := Validate(spec, []byte(strings.Replace(good, `"n":3`, `"n":3,"opt":"u"`, 1))); err != nil {
		t.Fatalf("payload with the optional key rejected: %v", err)
	}
	if err := Validate(spec, []byte(strings.Replace(good, `"cfg":{}`, `"cfg":null`, 1))); err != nil {
		t.Fatalf("null object (a nil map) rejected: %v", err)
	}
	cases := map[string]struct{ body, want string }{
		"bad object":     {strings.Replace(good, `"cfg":{}`, `"cfg":"x"`, 1), "$.cfg: want object"},
		"bad optional":   {strings.Replace(good, `"n":3`, `"n":3,"opt":1`, 1), "$.opt: want string"},
		"bad json":       {`{`, "unexpected end"},
		"not an object":  {`[]`, "want an object"},
		"missing key":    {`{"sagaId":"x"}`, "missing amount"},
		"extra key":      {strings.Replace(good, `"n":3`, `"n":3,"z":1`, 1), "undocumented z"},
		"bare amount":    {strings.Replace(good, `{"value":1.5,"currency":"EUR"}`, `1.5`, 1), "$.amount: want an object"},
		"string number":  {strings.Replace(good, `"n":3`, `"n":"3"`, 1), "$.n: want number"},
		"number string":  {strings.Replace(good, `"sagaId":"x"`, `"sagaId":1`, 1), "$.sagaId: want string"},
		"not an array":   {strings.Replace(good, `[{"type":"t"}]`, `{}`, 1), "want an array"},
		"bad array item": {strings.Replace(good, `{"type":"t"}`, `{"type":1}`, 1), "$.items[0].type: want string"},
		"bool leaf":      {strings.Replace(good, `"n":3`, `"n":true`, 1), "$.n: want number"},
		"not a list":     {strings.Replace(good, `"list":[1]`, `"list":1`, 1), "$.list: want array"},
		"bad example":    {strings.Replace(good, `"q":2`, `"q":"2"`, 1), "$.q: want number"},
	}
	for name, c := range cases {
		err := Validate(spec, []byte(c.body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want it to contain %q", name, err, c.want)
		}
	}
	if err := Validate(true, []byte(`1`)); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("unsupported spec: %v", err)
	}
}

func TestLoad_FindsTheRepositoryContracts(t *testing.T) {
	spec, err := Load("billing.json", "cmd.payment.transaction.authorize", "payload")
	if err != nil || spec.(map[string]any)["paymentMethodToken?"] == nil {
		t.Fatalf("Load: %v %v", spec, err)
	}
}

func TestLoadFrom(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs", "interfaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(root, "docs", "interfaces", "x.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}

	write(`{"t":{"payload":{"a":"string"}}}`)
	if spec, err := LoadFrom(deep, "x.json", "t", "payload"); err != nil || spec.(map[string]any)["a"] != "string" {
		t.Fatalf("Load: %v %v", spec, err)
	}
	if _, err := LoadFrom(deep, "x.json", "t", "response"); err == nil {
		t.Error("missing section accepted")
	}
	write(`{`)
	if _, err := LoadFrom(deep, "x.json", "t", "payload"); err == nil {
		t.Error("invalid json accepted")
	}
	if _, err := LoadFrom(deep, "nope.json", "t", "payload"); err == nil {
		t.Error("missing file accepted")
	}
}
