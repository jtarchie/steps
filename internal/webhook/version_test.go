package webhook

import (
	"maps"
	"net/http"
	"testing"
)

// The event is part of the version unless the pipeline gave an id AND the sender names the event in a header it does not sign: there the id is the whole identity, or one signed body is a new version under every event name it is sent with.
func TestAnUnsignedEventIsLeftOutOfAVersionThePipelineKeys(t *testing.T) {
	t.Parallel()

	id := func(Input) (string, error) { return "aaa", nil }

	for _, tc := range []struct {
		why      string
		receiver Receiver
		header   string
		body     string
		want     map[string]any
	}{
		{"github, the sender's id", Receiver{Provider: "github"}, "X-GitHub-Event", `{}`, map[string]any{"id": "d1", "event": "push"}},
		{"github, the pipeline's id", Receiver{Provider: "github", ID: id}, "X-GitHub-Event", `{}`, map[string]any{"id": "aaa"}},
		{"gitea, the pipeline's id", Receiver{Provider: "gitea", ID: id}, "X-Gitea-Event", `{}`, map[string]any{"id": "aaa"}},
		{"forgejo, the pipeline's id", Receiver{Provider: "forgejo", ID: id}, "X-Forgejo-Event", `{}`, map[string]any{"id": "aaa"}},
		{"bitbucket, the pipeline's id", Receiver{Provider: "bitbucket", ID: id}, "X-Event-Key", `{}`, map[string]any{"id": "aaa"}},
		{"sentry, the pipeline's id", Receiver{Provider: "sentry", ID: id}, "Sentry-Hook-Resource", `{}`, map[string]any{"id": "aaa"}},
		{"linear, the pipeline's id", Receiver{Provider: "linear", ID: id}, "Linear-Event", `{}`, map[string]any{"id": "aaa"}},
		{"gitlab, the pipeline's id", Receiver{Provider: "gitlab", ID: id}, "X-Gitlab-Event", `{}`, map[string]any{"id": "aaa"}},
		{"stripe signs its event in the body", Receiver{Provider: "stripe", ID: id}, "", `{"id":"evt_1","type":"charge.succeeded"}`, map[string]any{"id": "aaa", "event": "charge.succeeded"}},
	} {
		header := http.Header{}
		header.Set("X-GitHub-Delivery", "d1")

		if tc.header != "" {
			header.Set(tc.header, "push")
		}

		result, err := tc.receiver.Accept(Request{Method: http.MethodPost, Header: header, Body: []byte(tc.body)})
		if err != nil {
			t.Fatalf("%s: %v", tc.why, err)
		}

		if got := result.Delivery.Version; !maps.Equal(got, tc.want) {
			t.Errorf("%s: version = %v, want %v", tc.why, got, tc.want)
		}
	}
}

// Every provider says where its event comes from, so a new one cannot land with an unsigned event nobody marked.
func TestEveryHeaderEventIsMarkedUnsigned(t *testing.T) {
	t.Parallel()

	for name, provider := range Providers {
		_, req, _ := loadFixture(t, name)

		bare := Request{Header: http.Header{}, Body: req.Body}
		fromHeader := provider.Event(req) != "" && provider.Event(bare) == ""

		if fromHeader != provider.EventUnsigned {
			t.Errorf("%s: its fixture's event comes from a header = %v, and EventUnsigned = %v", name, fromHeader, provider.EventUnsigned)
		}
	}
}
