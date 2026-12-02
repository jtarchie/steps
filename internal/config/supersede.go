package config

import "encoding/json"

// SupersedeGet is the get whose supersede: groups this job's builds, ok false for a job that declares none.
func (j Job) SupersedeGet() (Step, bool) {
	for _, step := range j.Plan {
		if step.Supersede != "" {
			return step, true
		}
	}

	return Step{}, false
}

// SupersedeGroup is the version's value for field, JSON-encoded so "7" and 7 stay two groups. A version without the field is in no group: it is never superseded and supersedes nothing.
func SupersedeGroup(version map[string]any, field string) (string, bool) {
	value, ok := version[field]
	if !ok || value == nil {
		return "", false
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", false
	}

	return string(encoded), true
}
