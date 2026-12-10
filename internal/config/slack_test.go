package config

import (
	"testing"
)

func TestSlackSourcesRefuseACleartextBaseURLAndALiteralToken(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{slackMentionsType, slackReplyType, slackReactionType} {
		for _, tc := range []struct {
			name, source, want string
		}{
			{"the default", "{}", ""},
			{"https", "{base_url: https://slack.example.com}", ""},
			{"http on loopback", "{base_url: 'http://127.0.0.1:8080'}", ""},
			{"http on localhost", "{base_url: 'http://localhost:8080'}", ""},
			{"http off loopback", "{base_url: 'http://slack.example.com'}", "source.base_url: http is only accepted for a loopback host"},
			{"not a URL", "{base_url: slack.com}", "source.base_url must be an http(s) URL"},
			{"another scheme", "{base_url: 'ftp://slack.com'}", "source.base_url must be an http(s) URL"},
			{"a token name", "{token_env: SLACK_BOT_TOKEN}", ""},
			{"a literal token", "{token_env: xoxb-123-abc}", "source.token_env must be the NAME of an environment variable"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				path := writeConfig(t, `
resources:
- name: r
  type: `+kind+`
  source: `+tc.source+`
jobs:
- name: j
  plan:
  - task: t
    run: echo
`)

				if tc.want != "" {
					wantLoadError(t, path, tc.want)

					return
				}

				_, err := LoadConfig(path)
				if err != nil {
					t.Fatalf("LoadConfig: %v", err)
				}
			})
		}
	}
}
