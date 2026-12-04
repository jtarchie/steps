package e2e

// The fake GitHub's commit statuses, for the built-in github-status type.

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
)

type fakeStatus struct {
	SHA         string
	State       string
	Context     string
	Description string
	TargetURL   string
}

var fakeCommitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`) //nolint:gochecknoglobals // compiled once, read-only

func (f *fakeGitHub) statusRoutes(handle func(string, func(http.ResponseWriter, *http.Request)), repo string) {
	handle("POST "+repo+"/statuses/{sha}", f.createStatus)
}

// createStatus answers as GitHub does: a state outside its four, or a sha that names no commit, is a 422.
func (f *fakeGitHub) createStatus(w http.ResponseWriter, r *http.Request) {
	var status struct {
		State       string `json:"state"`
		Context     string `json:"context"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
	}

	err := json.NewDecoder(r.Body).Decode(&status)
	if err != nil || !slices.Contains([]string{"error", "failure", "pending", "success"}, status.State) {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"})

		return
	}

	sha := r.PathValue("sha")
	if !fakeCommitSHA.MatchString(sha) {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "No commit found for SHA: " + sha})

		return
	}

	f.nextID++
	f.statuses = append(f.statuses, fakeStatus{SHA: sha, State: status.State, Context: status.Context, Description: status.Description, TargetURL: status.TargetURL})

	respondJSON(w, http.StatusCreated, map[string]any{
		"id": f.nextID, "url": f.URL() + "/repos/" + f.repo + "/statuses/" + sha,
		"state": status.State, "context": status.Context, "description": status.Description, "target_url": status.TargetURL,
	})
}

// postedStatuses is every status a put set, in order.
func (f *fakeGitHub) postedStatuses() []fakeStatus {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.statuses)
}
