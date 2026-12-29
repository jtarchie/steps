package resource

// slack-reaction's check. Its in and out stay expressions (config/resource_types/slack-reaction.yml, which also says why the type works as it does); the check is here because Slack allows about 20 reactions.list calls a minute per token, so the resources on one token have to share them.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

var errSlackToken = errors.New("no Slack token")

func slackReactionCheck(ctx context.Context, c Call) ([]map[string]any, error) {
	versions, err := slackReactionVersions(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("check %q: %w", c.Type.Name, err)
	}

	slog.InfoContext(ctx, "resource.checked", "resource_type", c.Type.Name, "versions", len(versions))

	return versions, nil
}

func slackReactionVersions(ctx context.Context, c Call) ([]map[string]any, error) {
	source, err := config.ParseSlackReactionSource(c.Resource.Source)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	token, err := slackToken(ctx, source.TokenEnv, config.UnionEnv(c.Type.Env, c.Resource.Env))
	if err != nil {
		return nil, err
	}

	client := slackClient{base: source.BaseURL, token: token}

	reacted, err := client.sharedReactions(ctx, source.Limit, source.Pages)
	if err != nil {
		return nil, err
	}

	versions := []map[string]any{}

	for _, item := range reacted {
		mine, _ := item[reactionsMine].([]string)
		if !slices.Contains(mine, source.Emoji) || (source.Done != "" && slices.Contains(mine, source.Done)) {
			continue
		}

		// The item is this caller's own copy (CheckShare clones an answer), so the working key can come off it.
		delete(item, reactionsMine)

		versions = append(versions, item)
	}

	return versions, nil
}

// slackToken holds token_env to the rule the type's expressions follow (exprlang's env()): a secrets: key, or a variable the resource lists in env:.
func slackToken(ctx context.Context, name string, allow []string) (string, error) {
	token, ok := shell.SecretEnv(ctx)[name]
	if !ok && !slices.Contains(allow, name) {
		return "", fmt.Errorf("%w: source.token_env names $%s, which the resource's env: does not list", errSlackToken, name)
	}

	if !ok {
		token = os.Getenv(name)
	}

	if token == "" {
		return "", fmt.Errorf("%w: $%s is not set", errSlackToken, name)
	}

	return token, nil
}

type slackClient struct{ base, token string }

// reactionsMine is the key under which a listed message carries the emojis the token's own user left on it, until a check has filtered on them.
const reactionsMine = "mine"

// sharedReactions is reactions through the poll's CheckShare, when there is one: whoever asks first in a window asks for every resource on the token, whatever emoji each watches for. Unlike a shell check's, the answer may be shared by resources with secrets:, because the key is the token itself.
func (c slackClient) sharedReactions(ctx context.Context, limit, pages int) ([]map[string]any, error) {
	ask := func() ([]map[string]any, error) { return c.reactions(ctx, limit, pages) }

	share, _ := ctx.Value(checkShareKey{}).(*CheckShare)
	if share == nil {
		return ask()
	}

	sum := sha256.Sum256(fmt.Appendf(nil, "slack reactions.list %q %q %d %d", c.base, c.token, limit, pages))

	return share.do(ctx, hex.EncodeToString(sum[:]), ask)
}

// slackReacted is one item of reactions.list.
type slackReacted struct {
	Type    string `json:"type"`
	Channel string `json:"channel"`
	Message *struct {
		TS        string `json:"ts"`
		ThreadTS  string `json:"thread_ts"`
		User      string `json:"user"`
		Reactions []struct {
			Name  string   `json:"name"`
			Users []string `json:"users"`
		} `json:"reactions"`
	} `json:"message"`
}

// reactions is every message the token's user reacted to, oldest first: a version, and the emojis they left on it.
func (c slackClient) reactions(ctx context.Context, limit, pages int) ([]map[string]any, error) {
	var who struct {
		UserID string `json:"user_id"`
	}

	err := c.get(ctx, "auth.test", nil, &who)
	if err != nil {
		return nil, err
	}

	listed := []map[string]any{}
	cursor := ""

	for range pages {
		var page struct {
			Items    []slackReacted `json:"items"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}

		err = c.get(ctx, "reactions.list", url.Values{
			"user": {who.UserID}, "full": {"true"}, "limit": {strconv.Itoa(limit)}, "cursor": {cursor},
		}, &page)
		if err != nil {
			return nil, err
		}

		for _, item := range page.Items {
			if version := item.version(who.UserID); version != nil {
				listed = append(listed, version)
			}
		}

		cursor = page.Metadata.NextCursor
		if cursor == "" {
			break
		}
	}

	slices.SortStableFunc(listed, func(a, b map[string]any) int { return cmp.Compare(slackSeconds(a), slackSeconds(b)) })

	return listed, nil
}

// version is nil for what is not a message: a file or a file comment can be reacted to as well.
func (item slackReacted) version(me string) map[string]any {
	if item.Type != "message" || item.Message == nil {
		return nil
	}

	mine := []string{}

	for _, reaction := range item.Message.Reactions {
		if slices.Contains(reaction.Users, me) {
			mine = append(mine, reaction.Name)
		}
	}

	return map[string]any{
		"channel": item.Channel, "ts": item.Message.TS, "thread_ts": cmp.Or(item.Message.ThreadTS, item.Message.TS), "user": item.Message.User,
		reactionsMine: mine,
	}
}

// slackSeconds is a version's ts as a number: a Slack ts is a string, and sorting it as one misorders.
func slackSeconds(version map[string]any) float64 {
	ts, _ := version["ts"].(string)
	seconds, _ := strconv.ParseFloat(ts, 64)

	return seconds
}

func (c slackClient) get(ctx context.Context, method string, query url.Values, out any) error {
	var waited time.Duration

	for attempt := 0; ; attempt++ {
		reply, wait, err := c.once(retryContext(ctx, attempt, waited), method, query)
		if err != nil {
			return fmt.Errorf("slack %s: %w", method, err)
		}

		if worthRetrying(http.MethodGet, reply.status, wait, attempt) {
			err = sleepCtx(ctx, wait)
			if err != nil {
				return fmt.Errorf("slack %s: %w", method, err)
			}

			waited += wait

			continue
		}

		return decodeSlack(method, reply, out)
	}
}

func (c slackClient) once(ctx context.Context, method string, query url.Values) (apiReply, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, apiCallTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/"+method+"?"+query.Encode(), nil)
	if err != nil {
		return apiReply{}, 0, fmt.Errorf("%w", err)
	}

	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("User-Agent", "steps")

	response, err := apiHTTP.Do(request)
	if err != nil {
		return apiReply{}, 0, fmt.Errorf("%w", err)
	}

	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(response.Body, apiMaxBody+1))
	if err != nil {
		return apiReply{}, 0, fmt.Errorf("reading the answer: %w", err)
	}

	if len(body) > apiMaxBody {
		return apiReply{}, 0, fmt.Errorf("the answer is larger than %d bytes", apiMaxBody)
	}

	return apiReply{status: response.StatusCode, body: body}, retryDelay(response.Header, attemptBackoff), nil
}

// decodeSlack holds a 200 to ok: true, because Slack refuses with a 200 and ok: false, which read as an empty answer would look like nobody having reacted to anything.
func decodeSlack(method string, reply apiReply, out any) error {
	var verdict struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}

	err := json.Unmarshal(reply.body, &verdict)

	switch {
	case err == nil && verdict.Error != "":
		return fmt.Errorf("slack %s: %s", method, verdict.Error)
	case reply.status != http.StatusOK || err != nil || !verdict.OK:
		return fmt.Errorf("slack %s: %d %s", method, reply.status, http.StatusText(reply.status))
	}

	err = json.Unmarshal(reply.body, out)
	if err != nil {
		return fmt.Errorf("slack %s: the answer is not the shape asked for: %w", method, err)
	}

	return nil
}
