package config

import (
	"fmt"
	"path"
	"strings"
	"unicode"
)

// validateTestReports places test_reports: on task steps and holds each glob inside the step's working directory.
func (c *Config) validateTestReports() error {
	for i := range c.Jobs {
		err := c.Jobs[i].visitSteps(checkTestReports)
		if err != nil {
			return err
		}
	}

	return nil
}

func checkTestReports(label string, step *Step) error {
	if len(step.TestReports) == 0 {
		return nil
	}

	if step.Task == "" {
		return fmt.Errorf("%s: test_reports is only valid on task steps", label)
	}

	for _, glob := range step.TestReports {
		if !TestReportGlobValid(glob) {
			return fmt.Errorf("%s: test_reports glob %q must name files inside the working directory, with * and ? matching within one directory", label, glob)
		}
	}

	return nil
}

// TestReportGlobValid reports whether glob is one test_reports: accepts: relative, never climbing out, and spelled with only * and ? as wildcards, which is what lets it reach a shell with every other byte quoted.
func TestReportGlobValid(glob string) bool {
	cleaned, ok := ConfinedPath(".", glob)
	if glob == "" || !ok || cleaned == "." || path.IsAbs(glob) || strings.ContainsAny(glob, `[]\`) {
		return false
	}

	return !strings.ContainsFunc(glob, unicode.IsControl)
}
