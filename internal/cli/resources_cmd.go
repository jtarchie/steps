package cli

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jtarchie/steps/internal/web"
)

// ResourcesCmd groups what a person does to a resource a daemon holds.
type ResourcesCmd struct {
	Check ResourcesCheckCmd `cmd:"" help:"check a resource for new versions now, whether or not anything polls it"`
}

// ResourcesCheckCmd is Concourse's fly check-resource. Through the daemon, because the daemon is what checks: the ask is role-checked and lands in the activity log, and the command returns once the poller has it, not once the check ran.
type ResourcesCheckCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	Resource         string `arg:""   help:"resource to check"`

	From map[string]string `help:"check from this version (key=value, repeatable), filing the older versions the check reports so a pin can reach them; triggers nothing"`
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

	var payload []byte

	if len(r.From) > 0 {
		from := make(map[string]any, len(r.From))
		for key, value := range r.From {
			from[key] = value
		}

		payload, err = json.Marshal(web.CheckRequest{From: from})
		if err != nil {
			return fmt.Errorf("could not encode --from: %w", err)
		}
	}

	err = client.send(pipelinePath(name, "resources", r.Resource, "check"), payload, http.StatusAccepted)
	if err != nil {
		return err
	}

	sayf(streams.Out, "check requested: %s\n", r.Resource)

	return nil
}
