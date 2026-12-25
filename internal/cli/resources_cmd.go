package cli

import "net/http"

// ResourcesCmd groups what a person does to a resource a daemon holds.
type ResourcesCmd struct {
	Check ResourcesCheckCmd `cmd:"" help:"check a resource for new versions now, whether or not anything polls it"`
}

// ResourcesCheckCmd is Concourse's fly check-resource. Through the daemon, because the daemon is what checks: the ask is role-checked and lands in the activity log, and the command returns once the poller has it, not once the check ran.
type ResourcesCheckCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	Resource         string `arg:""   help:"resource to check"`
}

// Run asks the daemon's poller to check the resource.
func (r *ResourcesCheckCmd) Run(streams Streams) error {
	name, err := namedPipeline(r.Pipeline, "resources check")
	if err != nil {
		return err
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	err = client.post(pipelinePath(name, "resources", r.Resource, "check"), http.StatusAccepted)
	if err != nil {
		return err
	}

	sayf(streams.Out, "check requested: %s\n", r.Resource)

	return nil
}
