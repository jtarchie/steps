package venue

import (
	"context"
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
