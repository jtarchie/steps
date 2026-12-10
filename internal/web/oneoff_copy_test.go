package web

import (
	"net/http"
	"testing"
)

// #345: a one-off is an uploaded configuration or a copy of a served pipeline; asked for both, the daemon would have to pick one and run something nobody asked for.
func TestAOneOffNamingBothASourceAndAPipelineIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"both":      {`{"source":"jobs: []","pipeline":"app","jobs":["build"]}`, http.StatusBadRequest},
		"neither":   {`{"jobs":["build"]}`, http.StatusBadRequest},
		"a copy":    {`{"pipeline":"app","jobs":["build"]}`, http.StatusCreated},
		"an upload": {`{"source":"jobs: []","job":"build"}`, http.StatusCreated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server, manager := managedServer(t)

			code, body := call(t, server, http.MethodPost, oneOffPath, tc.body)

			reached := len(manager.set) > 0
			if code != tc.code || reached != (tc.code == http.StatusCreated) {
				t.Errorf("POST %s %s = %d, reaching the manager %v; want %d: %s", oneOffPath, tc.body, code, reached, tc.code, body)
			}
		})
	}
}
