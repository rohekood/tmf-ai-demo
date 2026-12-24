// Package contract checks message payloads against the machine-readable interface contracts in
// docs/interfaces/*.json, so a producer that drifts from its documented shape fails a test instead
// of surfacing at a consumer. It is used by tests only.
package contract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Load reads docs/interfaces/<file> (found by walking up from this source file's directory) and
// returns the named section of the entry for topic, e.g. section "payload" or "response".
func Load(file, topic, section string) (any, error) {
	_, here, _, _ := runtime.Caller(0)
	return LoadFrom(filepath.Dir(here), file, topic, section)
}

// LoadFrom is Load starting the walk at the absolute directory dir.
func LoadFrom(dir, file, topic, section string) (any, error) {
	for d := dir; ; d = filepath.Dir(d) {
		raw, err := os.ReadFile(filepath.Join(d, "docs", "interfaces", file))
		if err == nil {
			return section4(raw, file, topic, section)
		}
		if filepath.Dir(d) == d {
			return nil, fmt.Errorf("docs/interfaces/%s not found above %s", file, dir)
		}
	}
}

func section4(raw []byte, file, topic, section string) (any, error) {
	var doc map[string]map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	spec, ok := doc[topic][section]
	if !ok {
		return nil, fmt.Errorf("%s: no %q section for %q", file, section, topic)
	}
	return spec, nil
}

// Validate checks payload (the JSON a producer emitted) against spec (a contract section): the
// key sets must be equal at every level (a contract key written "name?" may be absent) and each
// leaf must have the documented JSON type. A leaf type is the first word of the contract string:
// uuid and string are JSON strings, decimal and integer are numbers, array is any JSON array,
// object is any JSON object (or null: an empty map); a contract number (an example value) is a
// number.
func Validate(spec any, payload []byte) error {
	var got any
	if err := json.Unmarshal(payload, &got); err != nil {
		return err
	}
	return check("$", spec, got)
}

func check(path string, spec, got any) error {
	switch s := spec.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want an object, got %T", path, got)
		}
		// A key written "name?" is optional: it may be absent, but if present it is checked.
		names := make(map[string]string, len(s))
		var diff []string
		for k := range s {
			name, optional := strings.CutSuffix(k, "?")
			names[name] = k
			if _, ok := g[name]; !ok && !optional {
				diff = append(diff, "missing "+name)
			}
		}
		for k := range g {
			if _, ok := names[k]; !ok {
				diff = append(diff, "undocumented "+k)
			}
		}
		if len(diff) > 0 {
			sort.Strings(diff)
			return fmt.Errorf("%s: %s", path, strings.Join(diff, ", "))
		}
		for name, sk := range names {
			gv, ok := g[name]
			if !ok {
				continue
			}
			if err := check(path+"."+name, s[sk], gv); err != nil {
				return err
			}
		}
		return nil
	case []any:
		g, ok := got.([]any)
		if !ok {
			return fmt.Errorf("%s: want an array, got %T", path, got)
		}
		for i, e := range g {
			if err := check(fmt.Sprintf("%s[%d]", path, i), s[0], e); err != nil {
				return err
			}
		}
		return nil
	case float64:
		return wantKind(path, "number", got)
	case string:
		word := strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '(' || r == ':' })[0]
		switch word {
		case "decimal", "integer":
			return wantKind(path, "number", got)
		case "array":
			return wantKind(path, "array", got)
		case "object":
			return wantKind(path, "object", got)
		default:
			return wantKind(path, "string", got)
		}
	}
	return fmt.Errorf("%s: unsupported contract element %T", path, spec)
}

func wantKind(path, kind string, got any) error {
	ok := false
	switch got.(type) {
	case float64:
		ok = kind == "number"
	case string:
		ok = kind == "string"
	case []any:
		ok = kind == "array"
	case map[string]any:
		ok = kind == "object"
	case nil:
		// A nil map marshals to null: an empty free-form object is allowed to be absent as null.
		ok = kind == "object"
	}
	if !ok {
		return fmt.Errorf("%s: want %s, got %T", path, kind, got)
	}
	return nil
}
