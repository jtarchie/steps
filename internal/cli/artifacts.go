package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/pipeline"
)

// errBringsHome marks a refusal by artifacts: placed, which a restart reads as the daemon's policy rather than the file's fault.
var errBringsHome = errors.New("copies workers' files to this machine, and artifacts: placed accepts none")

// checkArtifacts refuses a mistyped word, as checkFence does, and an --artifact-store, whose upload reads every tree on this machine.
func checkArtifacts(mode, store string) error {
	switch mode {
	case "", pipeline.ArtifactsAny, pipeline.ArtifactsWarn:
		return nil
	case pipeline.ArtifactsPlaced:
		if store != "" {
			return errors.New("artifacts: placed cannot be met with --artifact-store, which copies every cached output to this machine to upload it; drop one of the two")
		}

		return nil
	default:
		return fmt.Errorf("artifacts: %q is not a policy; want any, warn or placed", mode)
	}
}

// judgeArtifacts is what mode makes of cfg under ctx's workers: the lines warn lists, or placed's refusal of every one.
func judgeArtifacts(ctx context.Context, mode, name string, cfg *config.Config) ([]string, error) {
	if mode != pipeline.ArtifactsWarn && mode != pipeline.ArtifactsPlaced {
		return nil, nil
	}

	lines := pipeline.Landings(ctx, cfg)
	if mode == pipeline.ArtifactsPlaced && len(lines) > 0 {
		return nil, fmt.Errorf("%s %w; keep the steps that share an artifact on one docker worker, each with its own image:\n  %s", name, errBringsHome, strings.Join(lines, "\n  "))
	}

	return lines, nil
}

// bringsHome is what the policy lists for a configuration accept already passed, so there is nothing left to refuse.
func (d *daemon) bringsHome(name string, cfg *config.Config) []string {
	lines, _ := judgeArtifacts(d.base, d.artifacts, name, cfg)

	return lines
}

func sayBringsHome(out io.Writer, lines []string) {
	if len(lines) == 0 {
		return
	}

	sayf(out, "warning: artifacts: %d step(s) copy a worker's files to the daemon's machine:\n", len(lines))

	for _, line := range lines {
		sayf(out, "  %s\n", line)
	}
}

// artifactsFromConfigFile reads web.artifacts and the web.worker map it is judged against, for `steps validate --config`.
func artifactsFromConfigFile(ctx context.Context, path string) (context.Context, string, error) {
	top, err := readConfigFile(path)
	if err != nil {
		return ctx, "", err
	}

	web, _ := top["web"].(map[string]any)

	raw, ok := web["artifacts"]
	if !ok {
		return ctx, pipeline.ArtifactsAny, nil
	}

	mode, ok := raw.(string)
	if !ok {
		return ctx, "", fmt.Errorf("--config %s: web.artifacts must be a word, any, warn or placed", path)
	}

	store, _ := web["artifact-store"].(string)

	err = checkArtifacts(mode, store)
	if err != nil {
		return ctx, "", fmt.Errorf("--config %s: %w", path, err)
	}

	mapped, _ := web["worker"].(map[string]any)
	workers := make(map[string]string, len(mapped))

	for tag, url := range mapped {
		workers[tag] = fmt.Sprint(url)
	}

	ctx, err = pipeline.WithWorkers(ctx, workers)
	if err != nil {
		return ctx, "", fmt.Errorf("--config %s: %w", path, err)
	}

	return ctx, mode, nil
}
