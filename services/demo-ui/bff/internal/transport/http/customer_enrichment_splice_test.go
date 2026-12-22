package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// enrichWith runs enrichCustomerWithParty against a fake RPC client whose party reply is party.
func enrichWith(customer, party string) []byte {
	client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, _ string, _ any, _ map[string]any) ([]byte, error) {
		return []byte(party), nil
	}}
	h := NewHandler(client, nil)
	return h.enrichCustomerWithParty(context.Background(), httptest.NewRequest("GET", "/", nil), []byte(customer))
}

// legacyEnrich is the original map[string]any implementation, the reference the splice must match.
func legacyEnrich(customerBytes, partyBytes []byte) []byte {
	var customer map[string]any
	if json.Unmarshal(customerBytes, &customer) != nil {
		return customerBytes
	}
	if id, ok := customer["partyId"].(string); !ok || id == "" {
		return customerBytes
	}
	var party map[string]any
	if json.Unmarshal(partyBytes, &party) != nil || party["error"] != nil {
		return customerBytes
	}
	pType, _ := party["@type"].(string)
	name := ""
	switch pType {
	case "Individual":
		g, _ := party["givenName"].(string)
		f, _ := party["familyName"].(string)
		name = g + " " + f
	case "Organization":
		name, _ = party["tradingName"].(string)
	}
	customer["partyType"] = pType
	customer["partyName"] = name
	out, err := json.Marshal(customer)
	if err != nil {
		return customerBytes
	}
	return out
}

func decodeAny(t testing.TB, b []byte) any {
	t.Helper()
	if !json.Valid(b) {
		t.Fatalf("output is not valid JSON: %q", b)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

const (
	orgParty  = `{"@type":"Organization","tradingName":"X"}`
	indParty  = `{"@type":"Individual","givenName":"A","familyName":"B"}`
	orgSuffix = `"partyType":"Organization","partyName":"X"`
)

func TestEnrichSplice_Shapes(t *testing.T) {
	big := strings.Repeat("a", 5<<20)
	cases := []struct {
		name, customer, party, want string
	}{
		{"empty object", `{}`, orgParty, `{}`},
		{"leading whitespace", " \n\t{\"partyId\":\"p\"}", orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"trailing CRLF tab", "{\"partyId\":\"p\"}\r\n\t ", orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"spaced keys and values", "{ \"partyId\" : \"p\" , \"n\" : [ 1 , { \"k\" : \"}\" } ] }", orgParty, `{"partyId":"p","n":[1,{"k":"}"}],` + orgSuffix + `}`},
		{"partyType only nested", `{"a":{"partyType":1,"partyName":2},"partyId":"p"}`, orgParty, `{"a":{"partyType":1,"partyName":2},"partyId":"p",` + orgSuffix + `}`},
		{"partyType inside string value", `{"s":"x \"partyType\" partyName","partyId":"p"}`, orgParty, `{"s":"x \"partyType\" partyName","partyId":"p",` + orgSuffix + `}`},
		{"spaced partyType key", `{"partyId":"p","partyType" :1}`, orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"escaped partyType key", `{"party\u0054ype":"old","partyId":"p"}`, orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"escaped partyName key", `{"partyId":"p","\u0070artyName":"old"}`, orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"escaped partyId key", `{"party\u0049d":"p"}`, orgParty, `{"partyId":"p",` + orgSuffix + `}`},
		{"array body", `[{"partyId":"p"}]`, orgParty, `[{"partyId":"p"}]`},
		{"null body", `null`, orgParty, `null`},
		{"string body", `"partyId"`, orgParty, `"partyId"`},
		{"invalid body", `{"partyId":"p"`, orgParty, `{"partyId":"p"`},
		{"null party", `{"partyId":"p"}`, `null`, `{"partyId":"p","partyType":"","partyName":""}`},
		{"special chars in name", `{"partyId":"p"}`,
			`{"@type":"Organization","tradingName":"q\"b\\s</script>\u2028\u0001\ud83d\ude00é"}`,
			`{"partyId":"p","partyType":"Organization","partyName":"q\"b\\s</script>\u2028\u0001\ud83d\ude00é"}`},
		{"special chars individual", `{"partyId":"p"}`,
			`{"@type":"Individual","givenName":"</script>","familyName":"\u2029\t\n😀"}`,
			`{"partyId":"p","partyType":"Individual","partyName":"</script> \u2029\t\n😀"}`},
		{"multi-MB body", `{"x":"` + big + `","partyId":"p"}`, orgParty, `{"x":"` + big + `","partyId":"p",` + orgSuffix + `}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := enrichWith(c.customer, c.party)
			if !reflect.DeepEqual(decodeAnyLoose(got), decodeAnyLoose([]byte(c.want))) {
				t.Errorf("got %.200s, want %.200s", got, c.want)
			}
			if json.Valid([]byte(c.customer)) && !json.Valid(got) {
				t.Errorf("output not valid JSON: %.200s", got)
			}
			if json.Valid([]byte(c.customer)) {
				if want := legacyEnrich([]byte(c.customer), []byte(c.party)); !reflect.DeepEqual(decodeAnyLoose(got), decodeAnyLoose(want)) {
					t.Errorf("differs from legacy map semantics: got %.200s, legacy %.200s", got, want)
				}
			}
		})
	}
}

// decodeAnyLoose decodes b, or returns the raw string when it is not valid JSON (an
// unchanged invalid reply must compare equal to itself).
func decodeAnyLoose(b []byte) any {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	return v
}

// The previous map[string]any code matched keys exactly; struct decoding would have
// matched them case-insensitively. These pin the exact behaviour.
func TestEnrichSplice_KeysMatchExactly(t *testing.T) {
	cases := []struct {
		name, customer, party, want string
	}{
		{"PartyId not enriched", `{"PartyId":"p"}`, orgParty, `{"PartyId":"p"}`},
		{"pArtYId not enriched", `{"pArtYId":"p"}`, orgParty, `{"pArtYId":"p"}`},
		{"party Error ignored", `{"partyId":"p"}`, `{"Error":"x","@type":"Organization","tradingName":"X"}`, `{"partyId":"p",` + orgSuffix + `}`},
		{"party @TYPE ignored", `{"partyId":"p"}`, `{"@TYPE":"Organization","tradingName":"X"}`, `{"partyId":"p","partyType":"","partyName":""}`},
		{"party GivenName ignored", `{"partyId":"p"}`, `{"@type":"Individual","GivenName":"A","FamilyName":"B"}`, `{"partyId":"p","partyType":"Individual","partyName":" "}`},
		{"party TradingName ignored", `{"partyId":"p"}`, `{"@type":"Organization","TradingName":"X"}`, `{"partyId":"p","partyType":"Organization","partyName":""}`},
		{"PartyType does not trigger overwrite", `{"PartyType":"keep","partyId":"p"}`, orgParty, `{"PartyType":"keep","partyId":"p",` + orgSuffix + `}`},
		{"duplicate partyId last wins", `{"partyId":"p","partyId":""}`, orgParty, `{"partyId":"p","partyId":""}`},
		{"party duplicate error last wins", `{"partyId":"p"}`, `{"error":"x","error":null,"@type":"Organization","tradingName":"X"}`, `{"partyId":"p",` + orgSuffix + `}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := enrichWith(c.customer, c.party)
			if !reflect.DeepEqual(decodeAny(t, got), decodeAny(t, []byte(c.want))) {
				t.Errorf("got %s, want %s", got, c.want)
			}
			if want := legacyEnrich([]byte(c.customer), []byte(c.party)); !reflect.DeepEqual(decodeAny(t, got), decodeAny(t, want)) {
				t.Errorf("differs from legacy: got %s, legacy %s", got, want)
			}
		})
	}
}

// An escaped duplicate key must be replaced, not duplicated.
func TestEnrichSplice_EscapedKeyNotDuplicated(t *testing.T) {
	got := enrichWith(`{"party\u0054ype":"old","partyId":"p"}`, indParty)
	if n := strings.Count(string(got), "artyType") + strings.Count(string(got), "u0054ype"); n != 1 {
		t.Errorf("partyType key appears %d times in %s", n, got)
	}
}

// FuzzEnrichMatchesLegacy compares the splice with the original map[string]any code. The
// seed corpus runs in a normal go test; run `go test -fuzz FuzzEnrichMatchesLegacy` to explore.
func FuzzEnrichMatchesLegacy(f *testing.F) {
	for _, s := range [][2]string{
		{`{"partyId":"p"}`, `{"@type":"Organization","tradingName":"a\"b"}`},
		{` {"partyId":"p"} ` + "\n", `{"@type":"Individual","givenName":"</script>","familyName":"\u0001\u2028é"}`},
		{`{"a":{"partyType":1},"partyId":"p"}`, orgParty},
		{`{"s":"partyType","partyId":"p"}`, orgParty},
		{`{"party\u0054ype":1,"partyId":"p"}`, orgParty},
		{`{"partyId":"p","partyName":"o","partyType":"o"}`, indParty},
		{`{"PartyId":"p"}`, orgParty},
		{`{"partyId":"p"}`, `{"Error":"x","@TYPE":"Organization"}`},
		{`{"partyId":"p"}`, `{"error":"x"}`},
		{`{"partyId":"p"}`, `{"error":null}`},
		{`{"partyId":"p"}`, `null`},
		{`{"partyId":"p"}`, `[1]`},
		{`{"partyId":5}`, orgParty},
		{`{"partyId":"p","partyId":""}`, orgParty},
		{`{}`, `{}`},
		{`null`, `{}`},
		{`[]`, `{}`},
		{`"s"`, `{}`},
		{`{"partyId":"p"`, `{}`},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, customer, party string) {
		got := enrichWith(customer, party)
		want := legacyEnrich([]byte(customer), []byte(party))
		if !json.Valid([]byte(customer)) {
			if string(got) != customer {
				t.Fatalf("invalid customer changed: %q", got)
			}
			return
		}
		if !json.Valid(got) {
			t.Fatalf("output not valid JSON: %q (customer %q party %q)", got, customer, party)
		}
		if !reflect.DeepEqual(decodeAnyLoose(got), decodeAnyLoose(want)) {
			t.Fatalf("mismatch\ncustomer=%q party=%q\ngot =%s\nwant=%s", customer, party, got, want)
		}
	})
}
