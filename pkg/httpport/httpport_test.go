package httpport_test

import (
	"testing"

	"tmf/pkg/httpport"
)

func TestResolve(t *testing.T) {
	for _, tc := range []struct{ name, value, def, want string }{
		{"empty means the default", "", "8080", "8080"},
		{"empty means a different default", "", "8081", "8081"},
		{"a value wins over the default", "9099", "8080", "9099"},
		{"lower bound", "1", "8080", "1"},
		{"upper bound", "65535", "8080", "65535"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := httpport.Resolve(tc.value, tc.def)
			if err != nil || got != tc.want {
				t.Fatalf("Resolve(%q, %q) = %q, %v; want %q", tc.value, tc.def, got, err, tc.want)
			}
		})
	}
}

func TestResolveRejects(t *testing.T) {
	for _, bad := range []string{"0", "-1", "65536", "99999", "abc", "80a", " 80", "8080 ", "1.5", "0x50"} {
		got, err := httpport.Resolve(bad, "8080")
		want := `invalid HTTP_PORT "` + bad + `": must be an integer from 1 to 65535`
		if err == nil || err.Error() != want {
			t.Errorf("Resolve(%q) error = %v, want %q", bad, err, want)
		}
		if got != bad {
			t.Errorf("Resolve(%q) = %q, want the offending value echoed", bad, got)
		}
	}
}

func TestResolveChecksTheDefault(t *testing.T) {
	if _, err := httpport.Resolve("", "0"); err == nil {
		t.Fatal("an invalid default must be rejected")
	}
}

func TestValidate(t *testing.T) {
	for _, ok := range []string{"1", "80", "65535"} {
		if err := httpport.Validate(ok); err != nil {
			t.Errorf("Validate(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0", "65536", "x"} {
		if err := httpport.Validate(bad); err == nil {
			t.Errorf("Validate(%q) accepted", bad)
		}
	}
}
