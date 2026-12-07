package pipeline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/store"
)

type failingRunInputs struct {
	store.Versions
	err error
}

func (f failingRunInputs) RecordRunInput(context.Context, string, ...store.RunInput) error {
	return f.err
}

// A lost run-input row is what makes a later resume unable to re-open the version, so losing it must leave a warning behind — and recording it must not.
func TestRecordRunInputWarnsOnlyWhenTheRowIsLost(t *testing.T) {
	var buf bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	version := map[string]any{"ref": "abc"}

	recordRunInput(context.Background(), failingRunInputs{}, "src", "repo", version)

	if strings.Contains(buf.String(), "job.run_input_unrecorded") {
		t.Errorf("warned about a row that was recorded: %s", buf.String())
	}

	recordRunInput(context.Background(), failingRunInputs{err: errors.New("disk full")}, "src", "repo", version)

	if !strings.Contains(buf.String(), "job.run_input_unrecorded") || !strings.Contains(buf.String(), "disk full") {
		t.Errorf("a lost run-input row left no warning: %q", buf.String())
	}
}

type countingRunInputs struct {
	store.Versions
	calls *[][]store.RunInput
}

func (c countingRunInputs) RecordRunInput(_ context.Context, _ string, inputs ...store.RunInput) error {
	*c.calls = append(*c.calls, inputs)

	return nil
}

// A build's inputs reach the store in one write: filed one get at a time, a trigger reading between two of them saw a job that had not yet built its other versions, and queued it again (l1c0 built twice in the hundred-job mesh).
func TestTakeBuildFilesEveryInputInOneWrite(t *testing.T) {
	t.Parallel()

	var calls [][]store.RunInput

	resolution := setResolution{
		sets: []merkle.InputSet{{
			"repo":   {"ref": "a"},
			"config": {"ref": "b"},
			"image":  {"digest": "c"},
		}},
		resources: map[string]string{"repo": "repo", "config": "config", "image": "base"},
	}

	takeBuild(context.Background(), countingRunInputs{calls: &calls}, "deploy", nil, resolution, true, 0, nil)

	if len(calls) != 1 || len(calls[0]) != 3 {
		t.Fatalf("takeBuild filed its inputs in %d write(s) of %v, want one write of three", len(calls), calls)
	}

	if got, want := calls[0][1], (store.RunInput{Input: "image", Resource: "base", Version: `{"digest":"c"}`}); got != want {
		t.Errorf("second input = %+v, want %+v", got, want)
	}
}
