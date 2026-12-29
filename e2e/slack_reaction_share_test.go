package e2e

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestSlackReactionWatchersShareOneList: watchers on one token read the same reactions.list, each for its own emoji, so a daemon asks once per poll window. Asking once per watcher met Slack's rate limit on 43% of checks, 30s each (#406).
func TestSlackReactionWatchersShareOneList(t *testing.T) {
	t.Parallel()

	server, workspace := fakeSlack(t)

	var resources, jobs strings.Builder

	emojis := []string{"robot_face", "wrench", "fire_engine"}
	for _, emoji := range emojis {
		workspace.tag("C1", "100.000", emoji, "UBOT")

		fmt.Fprintf(&resources, "- name: %[1]s\n  type: slack-reaction\n  source: {base_url: %[2]q, emoji: %[1]s}\n", emoji, server.URL)
	}

	dir := t.TempDir()
	ran := dir + "/ran.log"

	for _, emoji := range emojis {
		fmt.Fprintf(&jobs, "- name: on-%[1]s\n  plan:\n  - get: %[1]s\n    trigger: true\n  - task: note\n    run: echo %[1]s >> %[2]s\n", emoji, ran)
	}

	path := pipelinePath(t, dir)

	err := os.WriteFile(path, []byte("resources:\n"+resources.String()+"jobs:\n"+jobs.String()), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && countLines(t, ran) < len(emojis) {
		time.Sleep(20 * time.Millisecond)
	}

	for _, emoji := range emojis {
		if linesEqual(t, ran, emoji) != 1 {
			t.Errorf("the %s watcher did not build once", emoji)
		}
	}

	// A build checks for itself and is never handed a shared answer, so: one list for the three polls, and one per build.
	if got := workspace.reactionPagesAsked(); got != 4 {
		t.Errorf("reactions.list was asked %d times for three watchers on one token, want 4 (one poll, three builds)", got)
	}
}
