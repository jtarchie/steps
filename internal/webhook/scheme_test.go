package webhook

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestAHexMACVerifiesInEitherCase: hex is case-insensitive, and a sender that writes its digest in uppercase signed the same bytes.
func TestAHexMACVerifiesInEitherCase(t *testing.T) {
	const secret = "secret"

	body := `{"a":"b"}`
	upper := strings.ToUpper(fuzzHexMAC([]byte(secret), body))

	custom := Request{Header: http.Header{"X-Sig": {"sha256=" + upper}}, Body: []byte(body)}
	if !(Scheme{Header: "X-Sig", Prefix: "sha256="}).Verify(custom, []byte(secret), time.Now()) {
		t.Error("a custom scheme refused an uppercase hex MAC")
	}

	pagerduty := Request{Header: http.Header{"X-Pagerduty-Signature": {"v1=" + upper}}, Body: []byte(body)}
	if !verifies("pagerduty", pagerduty, secret, time.Now()) {
		t.Error("pagerduty refused an uppercase hex MAC")
	}

	forged := Request{Header: http.Header{"X-Sig": {"sha256=" + upper[:len(upper)-1] + "G"}}, Body: []byte(body)}
	if (Scheme{Header: "X-Sig", Prefix: "sha256="}).Verify(forged, []byte(secret), time.Now()) {
		t.Error("a MAC that is not hex verified")
	}
}

// TestAPlainSchemeDoesNotParseTheBodyBeforeVerifying: a scheme with no expressions signs the raw body, so a forged request must not buy a JSON decode of up to max_body. Alloc count is the observable: decoding this body costs thousands of allocations, a bare HMAC check a handful.
func TestAPlainSchemeDoesNotParseTheBodyBeforeVerifying(t *testing.T) {
	body := []byte("[" + strings.Repeat(`{"a":"b"},`, 5000) + `{}]`)
	req := Request{Method: http.MethodPost, Header: http.Header{"X-Sig": {"forged"}}, Body: body}
	scheme := Scheme{Header: "X-Sig"}

	if scheme.Verify(req, []byte("secret"), time.Now()) {
		t.Fatal("forged signature verified")
	}

	if allocs := testing.AllocsPerRun(10, func() { scheme.Verify(req, []byte("secret"), time.Now()) }); allocs > 50 {
		t.Errorf("Verify made %.0f allocations on a forged request, want a bare HMAC check (the body was parsed first)", allocs)
	}
}
