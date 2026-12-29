package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	stepsmcp "github.com/jtarchie/steps/internal/mcp"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/secret"
	"github.com/jtarchie/steps/internal/shell"
)

// shortSecret is the length below which masking a value starts catching ordinary text.
const shortSecret = 8

type secretsKey struct{}

type runSecretsKey struct{}

// WithSecrets hands the daemon's sources to every run made under the context.
func WithSecrets(ctx context.Context, resolver *secret.Resolver) context.Context {
	return context.WithValue(ctx, secretsKey{}, resolver)
}

// CheckSecretSources refuses a reference to a source this daemon does not configure; it never runs one, since any local process can reach set's loopback endpoint and must not be able to trigger every prompt on the operator's screen.
func CheckSecretSources(ctx context.Context, cfg *config.Config) error {
	resolver, _ := ctx.Value(secretsKey{}).(*secret.Resolver)

	for _, ref := range cfg.SecretRefs() {
		if resolver == nil || !resolver.Has(ref.Source) {
			return fmt.Errorf("%s: no secret source %q is configured (the secret: section of the config file given to steps web or steps run --config)", ref, ref.Source)
		}
	}

	return nil
}

// withRunSecrets starts the run's memo, so every step of the run shares one lookup per reference. With no source configured the run still masks, since a load_var: hides what it captures.
func withRunSecrets(ctx context.Context) context.Context {
	resolver, _ := ctx.Value(secretsKey{}).(*secret.Resolver)
	if resolver == nil {
		secrets := &redact.Secrets{}

		return events.WithScrub(redact.WithSecrets(ctx, secrets), secrets.String)
	}

	return withSecretMemo(ctx, resolver.ForRun(), "")
}

// WithPollSecrets is the poller's resolution for one pipeline: no run, so answers are cached for ttl rather than per run.
func WithPollSecrets(ctx context.Context, pipelineName string, ttl time.Duration) context.Context {
	resolver, _ := ctx.Value(secretsKey{}).(*secret.Resolver)
	if resolver == nil {
		return ctx
	}

	return withSecretMemo(ctx, resolver.ForChecks(ttl), pipelineName)
}

// WithProbeSecrets is validate --live's resolution: no run and no poll, so one memo for the invocation, which is what lets a model whose key is a reference be probed with it.
func WithProbeSecrets(ctx context.Context, pipelineName string) context.Context {
	resolver, _ := ctx.Value(secretsKey{}).(*secret.Resolver)
	if resolver == nil {
		return ctx
	}

	return withSecretMemo(ctx, resolver.ForRun(), pipelineName)
}

// withSecretMemo installs memo for steps and resources alike; pipelineName is for a context with no build metadata to read it from (a poll).
func withSecretMemo(ctx context.Context, memo *secret.Run, pipelineName string) context.Context {
	memo.Span = events.StartSpan

	secrets := &redact.Secrets{}
	ctx = redact.WithSecrets(ctx, secrets)
	ctx = events.WithScrub(ctx, secrets.String)
	ctx = context.WithValue(ctx, runSecretsKey{}, memo)

	// A model's key goes to its HTTP client alone: resolved and masked like a step's secret, never exported to a shell. Job is empty under a poll, which has no job to name.
	ctx = agent.WithKeyLookup(ctx, pipelineName, func(ctx context.Context, name, ref string) (string, error) {
		meta := shell.MetadataFrom(ctx)

		env, err := lookupSecrets(ctx, secret.Ref{Pipeline: cmp.Or(meta.PipelineName, pipelineName), Job: meta.JobName}, map[string]string{name: ref})

		return env[name], err
	})

	// A server's token goes to its HTTP client alone, as a model's key does.
	ctx = stepsmcp.WithTokenLookup(ctx, pipelineName, func(ctx context.Context, name, ref string) (string, error) {
		meta := shell.MetadataFrom(ctx)

		env, err := lookupSecrets(ctx, secret.Ref{Pipeline: cmp.Or(meta.PipelineName, pipelineName), Job: meta.JobName}, map[string]string{name: ref})

		return env[name], err
	})

	return resource.WithSecretLookup(ctx, func(ctx context.Context, name string, secrets map[string]string) (map[string]string, error) {
		return lookupSecrets(ctx, secret.Ref{Pipeline: cmp.Or(shell.MetadataFrom(ctx).PipelineName, pipelineName), Job: shell.MetadataFrom(ctx).JobName, Resource: name}, secrets)
	})
}

// withStepSecrets resolves a step's secrets: map onto the context its commands run under; lazily, so a branch that never runs fetches nothing.
func withStepSecrets(ctx context.Context, secrets map[string]string) (context.Context, error) {
	if len(secrets) == 0 {
		return ctx, nil
	}

	meta := shell.MetadataFrom(ctx)

	env, err := lookupSecrets(ctx, secret.Ref{Pipeline: meta.PipelineName, Job: meta.JobName}, secrets)
	if err != nil {
		return ctx, err
	}

	return shell.WithSecretEnv(ctx, env), nil
}

// lookupSecrets resolves each name of a secrets: map through the context's memo, scoped by where (pipeline, job, resource), and registers each value for scrubbing before anything runs.
func lookupSecrets(ctx context.Context, where secret.Ref, secrets map[string]string) (map[string]string, error) {
	run, _ := ctx.Value(runSecretsKey{}).(*secret.Run)
	if run == nil {
		return nil, errors.New("secrets: this run has no secret source; only steps web resolves secrets")
	}

	env := make(map[string]string, len(secrets))

	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		ref, err := config.ParseSecretRef(secrets[name])
		if err != nil {
			return nil, fmt.Errorf("secrets.%s: %w", name, err)
		}

		where.Source, where.Name = ref.Source, ref.Name

		value, err := run.Lookup(ctx, where)
		if err != nil {
			return nil, fmt.Errorf("secrets.%s: %w", name, err)
		}

		// A short value still masks, and masks unrelated output too; said once so a mangled log has an explanation.
		if len(value) < shortSecret {
			slog.WarnContext(ctx, "secret.short", "secret", ref.String(), "bytes", len(value), "note", "masking it may also mask unrelated output")
		}

		redact.SecretsFrom(ctx).Add(value)

		env[name] = value
	}

	return env, nil
}
