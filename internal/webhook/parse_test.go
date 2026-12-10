package webhook

import "testing"

// TestParseRequestKeepsTheBodyAfterTheBlankLine: a hand-written capture has no Content-Length, and the body is everything after the headers.
func TestParseRequestKeepsTheBodyAfterTheBlankLine(t *testing.T) {
	req, err := ParseRequest([]byte("POST /hooks/push?x=1 HTTP/1.1\nX-GitHub-Event: push\n\n{\"after\":\"aaa\"}\n"))
	if err != nil {
		t.Fatal(err)
	}

	if string(req.Body) != "{\"after\":\"aaa\"}\n" || req.Header.Get("X-GitHub-Event") != "push" || req.Query.Get("x") != "1" || req.Method != "POST" {
		t.Errorf("parsed %+v body=%q", req, req.Body)
	}
}

// TestAPayloadIntegerIsAnInt64: as float64, 9007199254740993 reads as 9007199254740992; a fraction stays a float64, and a body json.Unmarshal would refuse is still no payload.
func TestAPayloadIntegerIsAnInt64(t *testing.T) {
	payload, _ := decodeJSON([]byte(`{"id":9007199254740993,"ratio":1.5,"list":[{"n":2}]}`)).(map[string]any)

	if got, ok := payload["id"].(int64); !ok || got != 9007199254740993 {
		t.Errorf("id = %#v, want int64 9007199254740993", payload["id"])
	}

	if got, ok := payload["ratio"].(float64); !ok || got != 1.5 {
		t.Errorf("ratio = %#v, want float64 1.5", payload["ratio"])
	}

	list, _ := payload["list"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["n"] != int64(2) {
		t.Errorf("list = %#v, want a nested integer converted too", payload["list"])
	}

	for _, body := range []string{`{"a":1} x`, `{"a":1}}`, "{\"a\":1}\v", `{"a":1e999}`, `not json`} {
		if got := decodeJSON([]byte(body)); got != nil {
			t.Errorf("%s decoded to %#v, want no payload", body, got)
		}
	}
}
