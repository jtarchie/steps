package workspace

// A step space for a step that runs on a worker (steps#138, rung 3; #143).
//
// An input another worker holds is left where it is: the space names it and
// its holder, and the venue offers it to the step's worker by digest, served
// from the store when one is configured and piped from the holder through
// this machine when not. Only an input whose declared name IS its artifact name can
// travel that way — the digest names the tree under the name it was filed
// as, and a renamed input would hash differently — so a mapped input is
// pulled here and materialized under its declared name as always.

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

func (b *isolatingBuild) PlacedPutSpace(ctx context.Context, label string, inputs []string, all bool) (StepSpace, map[string]RemoteArtifact, error) {
	if all {
		names, err := b.allArtifacts()
		if err != nil {
			return nil, nil, err
		}

		inputs = names
	}

	remote := b.leaveRemote(inputs, nil)

	space, err := b.newSpaceLeaving(ctx, label, inputs, nil, nil, nil, remote, false)
	if err != nil {
		return nil, nil, err
	}

	return space, remote, nil
}

// leaveRemote picks the inputs that can stay on their holders: held
// elsewhere, declared under the artifact's own name, and filed under it.
func (b *isolatingBuild) leaveRemote(inputs []string, inputMapping map[string]string) map[string]RemoteArtifact {
	remote := map[string]RemoteArtifact{}

	for _, in := range inputs {
		if mappedName(in, inputMapping) != in {
			continue
		}

		// A tree this machine's store holds has no worker to be offered from; it is brought home and sent like any local input.
		if held, ok := b.remoteArtifact(in); ok && held.Holder != "" && (held.Name == "" || held.Name == in) {
			remote[in] = held
		}
	}

	return remote
}
