package workspace

// A step space for a step that runs on a worker (steps#138, rung 3; #143): an input another worker holds is left where it is, and the venue offers it to the step's worker by digest, piping it through this machine only when that worker lacks it.

import (
	"context"
)

func (b *isolatingBuild) PlacedTaskSpace(ctx context.Context, label string, inputs, outputs []string, inputMapping, outputMapping map[string]string, lazy bool, here []string) (StepSpace, map[string]RemoteArtifact, error) {
	remote := b.leaveRemote(inputs, inputMapping)
	for _, name := range here {
		delete(remote, name)
	}

	space, err := b.newSpaceLeaving(ctx, label, inputs, outputs, inputMapping, outputMapping, remote, lazy)
	if err != nil {
		return nil, nil, err
	}

	return space, remote, nil
}

func (b *isolatingBuild) PlacedPutSpace(ctx context.Context, label string, inputs []string, all bool, here []string) (StepSpace, map[string]RemoteArtifact, error) {
	if all {
		names, err := b.allArtifacts()
		if err != nil {
			return nil, nil, err
		}

		inputs = names
	}

	remote := b.leaveRemote(inputs, nil)
	for _, name := range here {
		delete(remote, name)
	}

	space, err := b.newSpaceLeaving(ctx, label, inputs, nil, nil, nil, remote, false)
	if err != nil {
		return nil, nil, err
	}

	return space, remote, nil
}

// leaveRemote picks the inputs that can stay on their holders, by declared name; a digest names a tree whatever it is called, so a renamed input stays too.
func (b *isolatingBuild) leaveRemote(inputs []string, inputMapping map[string]string) map[string]RemoteArtifact {
	remote := map[string]RemoteArtifact{}

	for _, in := range inputs {
		// A tree this machine's store holds has no worker to be offered from; it is brought home and sent like any local input.
		if held, ok := b.remoteArtifact(mappedName(in, inputMapping)); ok && (held.Holder != "" || held.Inline()) {
			remote[in] = held
		}
	}

	return remote
}
