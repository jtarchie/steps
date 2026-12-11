package pipeline

import (
	"reflect"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// TestHeldPinsReachEveryGet: a get pinned inside a do: or a hook prunes the same as a top-level one, a number pinned in YAML is held as the text a version is matched by, and a get under its alias holds its resource's name.
func TestHeldPinsReachEveryGet(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Jobs: []config.Job{{
		Name: "deploy",
		Plan: []config.Step{
			{Get: "latest"},
			{Get: "every", Version: "every"},
			{Do: []config.Step{{Get: "nested", Version: map[string]any{"number": 87}}}},
			{Get: "alias", Resource: "real", Version: map[string]any{"ref": "abc"}},
		},
	}}}

	got := HeldPins(cfg, map[string]string{"sha": "x"})

	want := []store.HeldPin{
		{Fields: map[string]string{"sha": "x"}},
		{Resource: "nested", Fields: map[string]string{"number": "87"}},
		{Resource: "real", Fields: map[string]string{"ref": "abc"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("HeldPins = %+v, want %+v", got, want)
	}
}
