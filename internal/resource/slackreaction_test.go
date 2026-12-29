package resource

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

// slackReactions serves one message the caller's own user left emoji on, a user per token, counting each reactions.list.
func slackReactions(t *testing.T, emoji string) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var asked atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		me := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/api/auth.test" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "user_id": me})

			return
		}

		asked.Add(1)

		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{
			map[string]any{"type": "file"},
			map[string]any{"type": "message", "channel": "C-" + me, "message": map[string]any{
				"ts": "1.5", "user": "U2", "reactions": []any{map[string]any{"name": emoji, "users": []string{me}}},
			}},
		}})
	}))
	t.Cleanup(server.Close)

	return server, &asked
}

func reactionCall(url, emoji string) Call {
	return Call{
		Type:     config.ResourceType{Name: "slack-reaction", Env: []string{"SLACK_BOT_TOKEN"}, Config: config.ResourceTypeConfig{Expr: &config.ExprResourceConfig{}, Reactions: true}},
		Resource: config.Resource{Source: map[string]any{"base_url": url, "emoji": emoji}},
	}
}

func withSlackToken(ctx context.Context, token string) context.Context {
	return shell.WithSecretEnv(ctx, map[string]string{"SLACK_BOT_TOKEN": token})
}

// The key is the token, so one window's list is shared by every emoji watched on it and never with another user's.
func TestSlackReactionListIsSharedPerToken(t *testing.T) {
	t.Parallel()

	server, asked := slackReactions(t, "wrench")
	ctx := WithCheckShare(context.Background(), NewCheckShare(time.Hour))

	for _, want := range []struct {
		token, emoji, channel string
		asked                 int64
	}{
		{"UA", "wrench", "C-UA", 1},
		{"UA", "eyes", "", 1},
		{"UA", "wrench", "C-UA", 1},
		{"UB", "wrench", "C-UB", 2},
	} {
		versions, err := CheckVersions(withSlackToken(ctx, want.token), reactionCall(server.URL, want.emoji))
		if err != nil {
			t.Fatal(err)
		}

		if want.channel == "" {
			if len(versions) != 0 {
				t.Errorf("%s watching %s found %v, want nothing", want.token, want.emoji, versions)
			}
		} else if len(versions) != 1 || len(versions[0]) != 4 || versions[0]["channel"] != want.channel || versions[0]["thread_ts"] != "1.5" {
			t.Errorf("%s watching %s found %v, want one {channel: %s, ts, thread_ts, user}", want.token, want.emoji, versions, want.channel)
		}

		if asked.Load() != want.asked {
			t.Errorf("after %s watched %s, reactions.list was asked %d times, want %d", want.token, want.emoji, asked.Load(), want.asked)
		}
	}
}

// A throttled call is sent again after the wait Slack names, and an answer that is not Slack's names the status rather than reading as no reactions.
func TestSlackReactionCheckRetriesAndNamesTheStatus(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>proxy</html>"))
	}))
	t.Cleanup(server.Close)

	_, err := CheckVersions(withSlackToken(context.Background(), "UA"), reactionCall(server.URL, "eyes"))
	if err == nil || !strings.Contains(err.Error(), "slack auth.test: 403 Forbidden") {
		t.Errorf("err = %v, want the method and the status", err)
	}

	if calls.Load() != 2 {
		t.Errorf("auth.test was sent %d times, want 2", calls.Load())
	}
}

// The check follows env()'s rule, which the type's in and out follow: a variable the resource does not list is not read for it.
func TestSlackReactionTokenMustBeListed(t *testing.T) {
	t.Parallel()

	call := reactionCall("http://127.0.0.1:1", "eyes")
	call.Resource.Source["token_env"] = "SLACK_USER_TOKEN"

	_, err := CheckVersions(context.Background(), call)
	if err == nil || !strings.Contains(err.Error(), "$SLACK_USER_TOKEN, which the resource's env: does not list") {
		t.Errorf("err = %v, want the unlisted variable named", err)
	}
}
