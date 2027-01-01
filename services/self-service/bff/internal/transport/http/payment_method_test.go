package http

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

const testPaymentToken = "tok_mock_visa_4242"

// withPaymentMethod puts a payment method token into a checkout body that names none, so the
// tests of other checkout rules need not repeat it. The tests of the token itself send raw bodies.
func withPaymentMethod(body string) string {
	if strings.Contains(body, `"paymentDetails"`) {
		return body
	}
	return strings.Replace(body, "{", `{"paymentDetails":{"token":"`+testPaymentToken+`"},`, 1)
}

func rawCheckout(extra string) string { return cartBody(extra) }

func (r *callerRig) cartReply(total string) {
	r.replies[queryCartGet] = []byte(`{"id":"` + testCartID + `","customerId":"` + testCustomer + `"` + total + `}`)
}

// The provider token the shop sends reaches POCV's command as paymentMethodToken; nothing else of
// paymentDetails does (the command is an allow-list).
func TestCheckout_ThePaymentMethodTokenIsForwardedToTheSaga(t *testing.T) {
	r := newCallerRig()
	w := r.postRaw(checkoutPath, rawCheckout(`,"paymentDetails":{"method":"card","token":"`+testPaymentToken+`","cardNumber":"4111111111111111"}`), true)
	if w.Code != http.StatusAccepted {
		t.Fatalf("got %d %s, want 202", w.Code, w.Body)
	}
	if len(r.published) != 1 || r.published[0]["paymentMethodToken"] != testPaymentToken {
		t.Fatalf("published %v, want the token as paymentMethodToken", r.published)
	}
	if _, ok := r.published[0]["paymentDetails"]; ok {
		t.Errorf("the command must not carry the client's paymentDetails: %v", r.published[0])
	}
	if strings.Contains(toJSON(r.published[0]), "4111111111111111") {
		t.Errorf("raw card data reached the saga command: %v", r.published[0])
	}
}

func toJSON(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// A checkout with something to pay and no token, or a token that is not a provider token, is
// refused 422 with a code before the cart is submitted and without echoing the token.
func TestCheckout_MissingOrMalformedPaymentMethodIsRefused(t *testing.T) {
	big := strings.Repeat("a", 101)
	for name, tc := range map[string]struct{ extra, code string }{
		"no paymentDetails":     {``, codePaymentMethodRequired},
		"details without token": {`,"paymentDetails":{"method":"card"}`, codePaymentMethodRequired},
		"null token":            {`,"paymentDetails":{"token":null}`, codePaymentMethodRequired},
		"empty token":           {`,"paymentDetails":{"token":""}`, codePaymentMethodRequired},
		"details not an object": {`,"paymentDetails":"tok_mock_visa_4242"`, codePaymentMethodRequired},
		"token not a string":    {`,"paymentDetails":{"token":4242}`, codePaymentMethodInvalid},
		"token an object":       {`,"paymentDetails":{"token":{"a":1}}`, codePaymentMethodInvalid},
		"a card number":         {`,"paymentDetails":{"token":"4111111111111111"}`, codePaymentMethodInvalid},
		"a grouped card number": {`,"paymentDetails":{"token":"4111-1111-1111-1111"}`, codePaymentMethodInvalid},
		"too short":             {`,"paymentDetails":{"token":"tkn_1"}`, codePaymentMethodInvalid},
		"too long":              {`,"paymentDetails":{"token":"` + big + `"}`, codePaymentMethodInvalid},
		"free text":             {`,"paymentDetails":{"token":"my visa card"}`, codePaymentMethodInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCallerRig()
			w := r.postRaw(checkoutPath, rawCheckout(tc.extra), true)
			if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != tc.code {
				t.Fatalf("got %d %s, want 422 %s", w.Code, w.Body, tc.code)
			}
			if len(r.published) != 0 {
				t.Errorf("a refused checkout reached the saga: %v", r.published)
			}
			// The correlation id is a random UUID that can contain "4111" by chance and cannot echo
			// the token, so every other field of the refusal is checked.
			echoable := decode(t, w)
			delete(echoable, "correlationId")
			fields, _ := json.Marshal(echoable)
			for _, secret := range []string{"4111", "my visa", big} {
				if strings.Contains(string(fields), secret) {
					t.Errorf("the refusal echoes the token: %s", w.Body)
				}
			}
		})
	}
}

// A free cart (a total that is present and zero) charges nothing: it needs no token, and one that
// is given is not forwarded. A cart whose total is unknown or still being priced is not free.
func TestCheckout_AFreeCartNeedsNoPaymentMethod(t *testing.T) {
	r := newCallerRig()
	r.cartReply(`,"totalPriceAmount":0,"totalPriceCurrency":"EUR"`)
	if w := r.postRaw(checkoutPath, rawCheckout(``), true); w.Code != http.StatusAccepted {
		t.Fatalf("free cart without a token: got %d %s, want 202", w.Code, w.Body)
	}
	if _, ok := r.published[0]["paymentMethodToken"]; ok {
		t.Errorf("a free cart's command carries no token: %v", r.published[0])
	}

	r = newCallerRig()
	r.cartReply(`,"totalPriceAmount":0`)
	if w := r.postRaw(checkoutPath, rawCheckout(`,"paymentDetails":{"token":"`+testPaymentToken+`"}`), true); w.Code != http.StatusAccepted {
		t.Fatalf("free cart with a token: got %d %s, want 202", w.Code, w.Body)
	}
	if _, ok := r.published[0]["paymentMethodToken"]; ok {
		t.Errorf("a token given for a free cart is not forwarded: %v", r.published[0])
	}

	// A malformed token is refused even where none is needed: the client is wrong.
	r = newCallerRig()
	r.cartReply(`,"totalPriceAmount":0`)
	if w := r.postRaw(checkoutPath, rawCheckout(`,"paymentDetails":{"token":"4111111111111111"}`), true); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("free cart with a card number: got %d, want 422", w.Code)
	}

	for name, total := range map[string]string{
		"unpriced": ``,
		"null":     `,"totalPriceAmount":null`,
		"pricing":  `,"totalPriceAmount":0,"status":"Pricing"`,
		"charged":  `,"totalPriceAmount":0.01`,
		"a string": `,"totalPriceAmount":"0"`,
	} {
		r = newCallerRig()
		r.cartReply(total)
		w := r.postRaw(checkoutPath, rawCheckout(``), true)
		if name == "a string" {
			// The cart service never sends this; an unreadable reply is a bad gateway, not a free order.
			if w.Code == http.StatusAccepted {
				t.Errorf("%s: a checkout was accepted for a cart that is not free", name)
			}
			continue
		}
		if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != codePaymentMethodRequired {
			t.Errorf("%s: got %d %s, want 422 %s", name, w.Code, w.Body, codePaymentMethodRequired)
		}
	}
}

// The token is logged masked, never whole.
func TestCheckout_LogsThePaymentMethodMaskedOnly(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	r := newCallerRig()
	if w := r.postRaw(checkoutPath, rawCheckout(`,"paymentDetails":{"token":"`+testPaymentToken+`"}`), true); w.Code != http.StatusAccepted {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	out := buf.String()
	if strings.Contains(out, testPaymentToken) || !strings.Contains(out, "payment_method=tok_***4242") {
		t.Errorf("log must hold the masked token only: %s", out)
	}
}
