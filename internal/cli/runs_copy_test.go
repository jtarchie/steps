package cli

import (
	"bytes"
	"strings"
	"testing"
)

// Each is refused before a daemon is asked anything, so the target is one nothing listens on.
func TestRunsTriggerRefusesWhatOnlyACopyCanRun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"build", "test"}, "add --source"},
		{[]string{"build", "--input", "src=."}, "apply with --source"},
		{[]string{"build", "--source", "repo=cool"}, "want RESOURCE.FIELD=VALUE"},
		{[]string{"build", "--source", ".branch=cool"}, "want RESOURCE.FIELD=VALUE"},
		{[]string{"build", "--source", "repo.branch=cool", "--pin", "ref=abc", "--force"}, "--pin and --force"},
	} {
		var out bytes.Buffer

		err := RunWith(Streams{In: strings.NewReader(""), Out: &out, Err: &out}, append([]string{"runs", "trigger", "-p", "app", "--target", "http://127.0.0.1:1"}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("runs trigger %v = %v, want refused saying %q", tc.args, err, tc.want)
		}
	}
}

func TestParseSourcesSplitsAtTheFirstDot(t *testing.T) {
	t.Parallel()

	got, err := parseSources(map[string]string{"repo.branch": "cool", "repo.a.b": "c", "tools.uri": "/t"})
	if err != nil {
		t.Fatal(err)
	}

	if got["repo"]["branch"] != "cool" || got["repo"]["a.b"] != "c" || got["tools"]["uri"] != "/t" {
		t.Errorf("parseSources = %v", got)
	}
}
