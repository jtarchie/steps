package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jtarchie/steps/internal/web"
)

// ResourcesCmd groups what a person does to a resource a daemon holds.
type ResourcesCmd struct {
	List  ResourcesListCmd  `cmd:"" default:"withargs"                                                             help:"list a pipeline's resources: state, newest version, and the image each type runs from"`
	Check ResourcesCheckCmd `cmd:"" help:"check a resource for new versions now, whether or not anything polls it"`
}

// ResourcesListCmd is Concourse's fly resources, with the image each resource's type runs from.
type ResourcesListCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
}

// Run prints one row per resource.
func (r *ResourcesListCmd) Run(streams Streams) error {
	name, err := namedPipeline(r.Pipeline, "resources")
	if err != nil {
		return err
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	rows, err := client.resources(name)
	if err != nil {
		return err
	}

	if len(rows) == 0 {
		say(streams.Out, "no resources")

		return nil
	}

	writer := newTabWriter(streams.Out)

	_, _ = fmt.Fprintln(writer, "NAME\tTYPE\tSTATE\tVERSION\tTYPE IMAGE")

	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n", row.Name, row.Type, row.State, cmp.Or(row.Version, "-"), cmp.Or(row.Image, "-"))
	}

	return flush(writer)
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
