package venue

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/testsshd"
)

// A holder that does not answer is the holder's outage, not the consumer's: a Pull from it must not carry the marker that stalls whichever worker it was piping to.
func TestAHolderThatDoesNotAnswerIsNotTheConsumersStall(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	holder := "docker+ssh://nobody@127.0.0.1:1?identity=" + server.Identity + "&known_hosts=" + server.KnownHosts + "&ssh_config=none"

	_, err := Pull(context.Background(), holder, "sha256:00", t.TempDir())
	if err == nil {
		t.Fatal("a Pull from a holder nothing listens on succeeded")
	}

	if Unanswered(err) {
		t.Errorf("a dead holder's Pull is marked unanswered, which stalls the consumer: %v", err)
	}
}

// A holder's URL can name a key path and a host key; an error is logged and sent to telemetry, so it names the holder by address.
func TestAPullErrorNamesItsHolderByAddress(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)

	for _, holder := range []string{
		"docker+ssh://nobody@127.0.0.1:1?identity=" + server.Identity + "&known_hosts=" + server.KnownHosts + "&ssh_config=none",
		"ssh://nobody@127.0.0.1:1/tmp?identity=" + server.Identity,
	} {
		_, err := Pull(context.Background(), holder, "sha256:00", t.TempDir())
		if err == nil || strings.Contains(err.Error(), server.Identity) || strings.Contains(err.Error(), "identity=") {
			t.Errorf("Pull from %s = %v, want an error naming the holder without its key", holder, err)
		}
	}
}
