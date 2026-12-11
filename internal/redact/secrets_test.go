package redact

import (
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
)

func TestScrubberMasksAValueSplitAcrossWrites(t *testing.T) {
	t.Parallel()

	secrets := &Secrets{}
	secrets.Add("hunter2-is-the-password")

	var out strings.Builder

	scrubber := secrets.Writer(&out)

	for _, piece := range []string{"token=hunter2-", "is-the-", "password done\n"} {
		_, err := scrubber.Write([]byte(piece))
		if err != nil {
			t.Fatal(err)
		}
	}

	err := scrubber.Flush()
	if err != nil {
		t.Fatal(err)
	}

	if got := out.String(); got != "token=*** done\n" {
		t.Errorf("scrubbed = %q, want %q", got, "token=*** done\n")
	}
}

func TestSecretsMaskEachLineOfAMultiLineValue(t *testing.T) {
	t.Parallel()

	secrets := &Secrets{}
	secrets.Add("-----BEGIN KEY-----\nAAAAsecretbody\n-----END KEY-----")

	got := secrets.String("line two alone: AAAAsecretbody")
	if strings.Contains(got, "AAAAsecretbody") {
		t.Errorf("a line of a multi-line secret survived: %q", got)
	}
}

func TestNilSecretsPassThrough(t *testing.T) {
	t.Parallel()

	var secrets *Secrets

	var out strings.Builder

	scrubber := secrets.Writer(&out)

	_, _ = scrubber.Write([]byte("plain"))
	_ = scrubber.Flush()

	if out.String() != "plain" || secrets.String("plain") != "plain" {
		t.Errorf("a nil Secrets changed the text: %q", out.String())
	}
}

// Only a tail that could still become a value waits; anything else reaches the stream at once, so a step that prints a line and goes quiet is not hidden from the live view.
func TestScrubberHoldsBackOnlyAPossibleValue(t *testing.T) {
	t.Parallel()

	secrets := &Secrets{}
	secrets.Add("hunter2-is-the-password")

	var out strings.Builder

	scrubber := secrets.Writer(&out)

	_, _ = scrubber.Write([]byte("building...\n"))

	if out.String() != "building...\n" {
		t.Errorf("a line with no part of a value was held back: %q", out.String())
	}

	_, _ = scrubber.Write([]byte("next hunt"))

	if out.String() != "building...\nnext " {
		t.Errorf("after a possible start of a value, the stream = %q, want it held from hunt", out.String())
	}
}

// A service-account key is JSON: its braces and short lines are structure, and masking them would mangle every brace the run prints.
func TestSecretsSkipShortLinesOfAMultiLineValue(t *testing.T) {
	t.Parallel()

	secrets := &Secrets{}
	secrets.Add("{\n  \"private_key\": \"MIIEvAIBADANBgkqhkiG9w0BAQEFAASC\"\n}")

	if got := secrets.String(`{"ok": true}`); got != `{"ok": true}` {
		t.Errorf("ordinary JSON was masked: %q", got)
	}

	if got := secrets.String(`key="private_key": "MIIEvAIBADANBgkqhkiG9w0BAQEFAASC"`); strings.Contains(got, "MIIEvAIBADANBgkqhkiG9w0BAQEFAASC") {
		t.Errorf("the key's own line survived: %q", got)
	}
}

// heldTail must find the longest tail that starts a value, including one that starts mid-way through another occurrence of its first byte.
func TestHeldTailFindsTheLongestPossibleStart(t *testing.T) {
	t.Parallel()

	secrets := &Secrets{}
	secrets.Add("aab-secret-value")

	for text, want := range map[string]int{
		"xx a":     1,
		"xx aa":    2,
		"xx aab-s": 5,
		"xx b":     0,
		"aaab-se":  6,
	} {
		if got := secrets.heldTail(text); got != want {
			t.Errorf("heldTail(%q) = %d, want %d", text, got, want)
		}
	}
}

func BenchmarkScrubberWriteWithALongSecret(b *testing.B) {
	secrets := &Secrets{}
	secrets.Add(strings.Repeat("k", 64<<10))

	scrubber := secrets.Writer(io.Discard)
	line := []byte("progress 42% ...\n")

	for b.Loop() {
		_, _ = scrubber.Write(line)
	}
}

// A value reaches text in more spellings than its own: json.Marshal escapes quotes, backslashes and (by default) & < >, and a URL query escapes most punctuation.
func TestSecretsMaskAValueInItsEncodedSpellings(t *testing.T) {
	t.Parallel()

	for name, value := range map[string]string{
		"punctuation": `a&b"c\d<e>f`,
		"presigned":   "https://bucket.s3.amazonaws.com/k?X-Amz-Credential=AKIA%2F1&X-Amz-Signature=deadbeef",
	} {
		secrets := &Secrets{}
		secrets.Add(value)

		html, err := json.Marshal(map[string]string{"v": value})
		if err != nil {
			t.Fatal(err)
		}

		var plain strings.Builder

		encoder := json.NewEncoder(&plain)
		encoder.SetEscapeHTML(false)

		err = encoder.Encode(value)
		if err != nil {
			t.Fatal(err)
		}

		for text, want := range map[string]string{
			string(html):                    `{"v":"***"}`,
			plain.String():                  "\"***\"\n",
			"u?v=" + url.QueryEscape(value): "u?v=***",
		} {
			if got := secrets.String(text); got != want {
				t.Errorf("%s: String(%q) = %q, want %q", name, text, got, want)
			}
		}
	}
}

// JSON inside a JSON string escapes the value's own escapes again, so neither the raw nor the once-escaped spelling appears in the text.
func TestSecretsMaskAValueEncodedTwice(t *testing.T) {
	t.Parallel()

	value := `pa"ss\wo&rd-0f9a`

	secrets := &Secrets{}
	secrets.Add(value)

	for _, escapeHTML := range []bool{false, true} {
		inner, err := json.Marshal(map[string]string{"token": value})
		if err != nil {
			t.Fatal(err)
		}

		var outer strings.Builder

		encoder := json.NewEncoder(&outer)
		encoder.SetEscapeHTML(escapeHTML)

		err = encoder.Encode(map[string]string{"result": string(inner)})
		if err != nil {
			t.Fatal(err)
		}

		want := `{"result":"{\"token\":\"***\"}"}` + "\n"
		if got := secrets.String(outer.String()); got != want {
			t.Errorf("escapeHTML=%v: String(%q) = %q, want %q", escapeHTML, outer.String(), got, want)
		}
	}
}
