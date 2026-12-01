package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/jtarchie/steps/internal/web"
)

// WorkersCmd is about the daemon's --worker machines rather than any one pipeline's.
type WorkersCmd struct {
	Floor WorkersFloorCmd `cmd:"" help:"set how many machines an exclusive pool keeps launched, until the daemon restarts"`
}

// WorkersFloorCmd goes over HTTP because the floor lives in the daemon's memory, which is also why a restart goes back to the --worker ?min=: cron or launchd runs it to keep machines warm only in working hours.
type WorkersFloorCmd struct {
	TargetFlags `embed:""`
	Tag         string `arg:""   help:"the --worker tag whose pool to change"`
	Floor       int    `arg:""   help:"how many machines to keep launched, busy or idle; 0 keeps none"`
}

// Run sets the floor.
func (w *WorkersFloorCmd) Run(streams Streams) error {
	if w.Floor < 0 {
		return fmt.Errorf("steps workers floor: %d is not a number of machines", w.Floor)
	}

	client, err := newDaemonClient(w.Target)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(web.FloorRequest{Floor: w.Floor})
	if err != nil {
		return fmt.Errorf("could not encode the floor: %w", err)
	}

	err = client.send("/api/workers/"+url.PathEscape(w.Tag)+"/floor", payload, http.StatusNoContent)
	if err != nil {
		return err
	}

	sayf(streams.Out, "worker %s: keeping %d machines launched until the daemon restarts, when its --worker ?min= applies again\n", w.Tag, w.Floor)

	return nil
}
