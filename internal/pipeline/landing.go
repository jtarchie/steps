package pipeline

// What a daemon's artifacts: policy judges (steps#412): every place a worker's files would be copied to the machine steps runs on.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/venue"
)

// The words artifacts: takes.
const (
	ArtifactsAny    = "any"
	ArtifactsWarn   = "warn"
	ArtifactsPlaced = "placed"
)

var errMustStayPlaced = errors.New("this daemon's artifacts: placed keeps a worker's files off this machine; keep the steps that share them on one docker worker, and give each its own image")

// WithArtifacts holds every run under ctx to mode, for the copies Landings cannot see before one: a matrix whose cells ran on different machines, two machines of one pool.
func WithArtifacts(ctx context.Context, mode string) context.Context {
	switch mode {
	case ArtifactsWarn:
		return venue.WithLanding(ctx, func(ctx context.Context, what string) error {
			events.Note(ctx, events.NoteWarn, "artifacts: warn: copying "+what+" to this machine")

			return nil
		})
	case ArtifactsPlaced:
		return venue.WithLanding(ctx, func(_ context.Context, what string) error {
			return fmt.Errorf("copying %s to this machine: %w", what, errMustStayPlaced)
		})
	default:
		return ctx
	}
}

// landings follows one job's artifacts through its plan: at is the tag of the worker each lies on, and one missing from it is on this machine.
type landings struct {
	cfg     *config.Config
	workers map[string]venue.Worker
	at      map[string]string
	lines   []string
}

// Landings lists each step of cfg that is certain to copy a worker's files to this machine, given ctx's --worker mappings.
func Landings(ctx context.Context, cfg *config.Config) []string {
	walk := landings{cfg: cfg, workers: workersFrom(ctx)}

	for i := range cfg.Jobs {
		walk.at = map[string]string{}

		_ = cfg.Jobs[i].VisitSteps(func(label string, step *config.Step) error {
			walk.step(label, *step)

			return nil
		})
	}

	return walk.lines
}

// carries is what a step reads and writes, by artifact name.
type carries struct {
	reads, writes []string
	readsHere     bool
}

func (l *landings) step(label string, step config.Step) {
	moved := l.carried(step)

	tag := placementTag(step)
	if worker, ok := l.workers[tag]; !ok || worker.Scheme == venue.SchemeLocal {
		tag = ""
	}

	for _, name := range moved.reads {
		l.read(label, name, tag, moved.readsHere)
	}

	for _, name := range moved.writes {
		l.write(label, name, tag, slices.Contains(moved.reads, name))
	}
}

func (l *landings) read(label, name, tag string, here bool) {
	holder := l.at[name]

	switch {
	case holder == "":
	case tag == "" || here:
		l.add("%s reads %q on this machine, and worker %q holds it", label, name, holder)
	case !l.workers[holder].SameMachine(l.workers[tag]):
		l.add("%s reads %q on worker %q, and worker %q holds it: it is piped through this machine", label, name, tag, holder)
	}
}

func (l *landings) write(label, name, tag string, edits bool) {
	holder := l.at[name]
	delete(l.at, name)

	switch {
	case tag == "":
	case l.workers[tag].Scheme == venue.SchemeSSH:
		l.add("%s leaves %q on worker %q, and an ssh:// worker keeps nothing between steps", label, name, tag)
	case edits && holder == "":
		l.add("%s edits %q on worker %q, and it was made on this machine, which its changes come back to", label, name, tag)
	default:
		l.at[name] = tag
	}
}

func (l *landings) add(format string, args ...any) {
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// carried is empty for a step that moves no tree: a block, a load_var:, one that does not resolve, which its own validator names.
func (l *landings) carried(step config.Step) carries {
	switch kind, _ := step.Kind(); kind {
	case config.StepKindGet:
		return carries{writes: []string{step.Get}}
	case config.StepKindPut:
		return l.putCarries(step)
	case config.StepKindTask:
		task, err := l.cfg.ResolveTask(step)
		if err != nil {
			return carries{}
		}

		return carries{reads: mappedNames(task.Inputs, task.InputMapping), writes: mappedNames(task.Outputs, task.OutputMapping)}
	case config.StepKindAgent:
		agent, err := l.cfg.ResolveAgentInvocation(step)
		if err != nil {
			return carries{}
		}

		return carries{reads: step.InputNames(), writes: step.Outputs, readsHere: agent.CLI != "" && agent.CLISettings != ""}
	case config.StepKindTry, config.StepKindInParallel, config.StepKindRace, config.StepKindEnsemble, config.StepKindLoadVar, config.StepKindApproval, config.StepKindAsk, config.StepKindDo:
	}

	return carries{}
}

func (l *landings) putCarries(step config.Step) carries {
	resource, err := l.cfg.FindResource(step.PutResourceName())
	if err != nil {
		return carries{}
	}

	resourceType, err := l.cfg.FindResourceType(resource.Type)
	if err != nil {
		return carries{}
	}

	// Only the files its params name are read, each out of the worker's copy.
	if _, known := rsrc.PutFiles(*resourceType, step.Params); known {
		return carries{}
	}

	if step.InputsAll() {
		return carries{reads: slices.Sorted(maps.Keys(l.at))}
	}

	return carries{reads: step.InputNames()}
}

func mappedNames(names []string, mapping map[string]string) []string {
	mapped := make([]string, 0, len(names))

	for _, name := range names {
		if to, ok := mapping[name]; ok {
			name = to
		}

		mapped = append(mapped, name)
	}

	return mapped
}
