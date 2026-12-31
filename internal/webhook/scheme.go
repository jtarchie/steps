package webhook

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // a sender's choice of HMAC-SHA1 is still a keyed MAC, and some senders offer nothing else
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"hash"
	"maps"
	"slices"
	"strings"
	"time"
)

// Custom is the provider whose scheme is the resource's own source.signature.
const Custom = "custom"

// Scheme is an HMAC carried in one header. It is what provider: custom compiles into and what hmacBody is at its defaults (hex, sha256, the raw body signed), so a described scheme and a built-in one are checked by the same code.
type Scheme struct {
	Header    string
	Prefix    string
	Encoding  string
	Algorithm string
	// Signed builds the message the sender signed; nil means the raw body.
	Signed func(Input) (string, error)
	// Timestamp, when set, is the unix time the sender signed, refused outside Tolerance. It only protects anything when Signed includes it.
	Timestamp func(Input) (string, error)
}

// Verify is the Provider.Verify for this scheme. An expression that fails to evaluate verifies nothing.
func (s Scheme) Verify(r Request, secret []byte, now time.Time) bool {
	got, found := strings.CutPrefix(r.Header.Get(s.Header), s.Prefix)
	if !found {
		return false
	}

	message := r.Body

	// Parsing the body is the cost a forged request must not be able to buy, so only a scheme whose expressions read it pays, and only on its way to the MAC.
	var in Input
	if s.Signed != nil || s.Timestamp != nil {
		in = r.input(Custom, "")
	}

	if s.Signed != nil {
		signed, err := s.Signed(in)
		if err != nil {
			return false
		}

		message = []byte(signed)
	}

	if s.Timestamp != nil {
		stamp, err := s.Timestamp(in)
		if err != nil || !fresh(stamp, now) {
			return false
		}
	}

	mac := hmac.New(s.hash(), secret)
	mac.Write(message)

	if s.Encoding == "base64" {
		return hmac.Equal([]byte(got), []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))))
	}

	return equalHex(got, mac.Sum(nil))
}

// once is Provider.Once for this scheme: nil when it signs no timestamp, since a sender may then mean the same text twice.
func (s Scheme) once() func(Request) string {
	if s.Timestamp == nil {
		return nil
	}

	return func(r Request) string {
		in := r.input(Custom, "")
		signed := string(r.Body)

		if s.Signed != nil {
			// Verify evaluated both on this delivery already, so neither fails here.
			signed, _ = s.Signed(in)
		}

		stamp, _ := s.Timestamp(in)

		return stamp + ":" + signed
	}
}

func (s Scheme) hash() func() hash.Hash {
	switch s.Algorithm {
	case "sha1":
		return sha1.New
	case "sha512":
		return sha512.New
	default:
		return sha256.New
	}
}

// ProviderNames is every value source.provider may take, sorted: the table, and custom.
func ProviderNames() []string {
	return slices.Sorted(slices.Values(append(slices.Collect(maps.Keys(Providers)), Custom)))
}
