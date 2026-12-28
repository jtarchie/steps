package agent

// assert: on an agent step — what the model said, what it decided, and which
// tools it actually called.

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/shell"
)

// assertAgentResponse checks an agent step's assert (stdout, verdict,
// tool_calls, and/or files — an agent has no exit code) against what the
// conversation produced. Every field that is set must pass; a mismatch on
// any is a task-level failure so the step fails and its on_failure hook
// fires. A nil assert, or one with no field set, is a no-op. dir is the
// step's own working directory (prepared.space.Dir()), checked for
// assert.files: before it is captured into the artifact store.
func assertAgentResponse(assert *config.Assert, res conversationResult, dir string) error {
	if assert == nil {
		return nil
	}

	if assert.Stdout != nil && !strings.Contains(res.text, *assert.Stdout) {
		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(fmt.Errorf("assert.stdout: response does not contain %q", *assert.Stdout))
	}

	// An empty res.verdict here means the model finished without calling the
	// required verdict tool, which the conversation loop already treats as a
	// failure — so this reports the mismatch rather than shadowing that error.
	if assert.Verdict != nil && res.verdict != *assert.Verdict {
		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(fmt.Errorf("assert.verdict: want %q, got %q", *assert.Verdict, res.verdict))
	}

	if len(assert.ToolCalls) > 0 {
		err := matchToolCallTrajectory(assert.ToolCalls, res.trajectory)
		if err != nil {
			//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
			return outcome.Fail(withNudgeHint(err, assert.Nudge))
		}
	}

	err := config.AssertFilesMismatch(assert.Files, dir)
	if err != nil {
		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(withNudgeHint(err, assert.Nudge))
	}

	err = config.AssertShapeMismatch(assert.Shape, dir)
	if err != nil {
		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(withNudgeHint(err, assert.Nudge))
	}

	return nil
}

// withNudgeHint tells an operator reading an unmet obligation that the model
// could have been told. assert.files: used to nudge unconditionally, so the
// first run after that changed would otherwise fail on a prompt that worked
// yesterday with nothing saying why; naming the flag makes it a one-line
// migration. A step that already nudged and still failed gets the bare error.
func withNudgeHint(err error, nudged bool) error {
	if nudged {
		return err
	}

	return fmt.Errorf("%w (set assert.nudge: true to tell the model while it can still act)", err)
}

// matchToolCallTrajectory reports whether want appears, in order, as a
// SUBSEQUENCE of got: every expected call must be matched, in the given
// order, but any number of unexpected calls may appear before, between, or
// after them. Each expected entry matches a call with the same name whose
// arguments are a SUPERSET of the entry's args — every listed key must be
// present with an equal value, extra actual arguments ignored. Both rules are
// ported from secret-agent's eval matcher (internal/eval), which this
// feature's semantics deliberately mirror.
//
// On failure the error names the first expected call that could not be
// matched and prints the observed trajectory, so a fixture failure is
// debuggable without re-running with verbose logging.
func matchToolCallTrajectory(want []config.ExpectedToolCall, got []recordedToolCall) error {
	matched := matchToolCallPrefix(want, got)
	if matched < len(want) {
		return fmt.Errorf("assert.tool_calls: no call matching %s after the previously matched calls; got %s",
			describeExpectedCall(want[matched]), describeTrajectory(got))
	}

	return nil
}

// matchToolCallPrefix walks want against got as a subsequence and reports how
// many leading entries of want were matched — len(want) when every one was.
// want[matched:] is therefore what the model still owes, in order: because
// extras are ignored anywhere, appending those calls in that order satisfies
// the assert from any trajectory, so there is no unrecoverable state and a
// nudge needs no omission-versus-order split.
func matchToolCallPrefix(want []config.ExpectedToolCall, got []recordedToolCall) int {
	next := 0

	for matched, expected := range want {
		found := false

		for ; next < len(got); next++ {
			if toolCallMatches(expected, got[next]) {
				next++
				found = true

				break
			}
		}

		if !found {
			return matched
		}
	}

	return len(want)
}

// toolCallMatches reports whether one observed call satisfies one expected
// entry: same name, and every expected argument present with an equal value.
// Values compare as strings via fmt.Sprint, since a tool's arguments are
// rendered into its run: template as strings regardless of the JSON type the
// model emitted.
func toolCallMatches(want config.ExpectedToolCall, got recordedToolCall) bool {
	if want.Name != got.name {
		return false
	}

	for key, wantValue := range want.Args {
		actual, present := got.args[key]
		if !present || fmt.Sprint(actual) != wantValue {
			return false
		}
	}

	return true
}

func describeExpectedCall(want config.ExpectedToolCall) string {
	if len(want.Args) == 0 {
		return fmt.Sprintf("%q", want.Name)
	}

	keys := make([]string, 0, len(want.Args))
	for key := range want.Args {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, fmt.Sprintf("%s=%q", key, want.Args[key]))
	}

	return fmt.Sprintf("%q with %s", want.Name, strings.Join(pairs, " "))
}

// describeTrajectory renders the observed calls for a mismatch message, names
// only — argument values can be large (a whole review body) and the name
// sequence is what makes an ordering mismatch legible.
func describeTrajectory(got []recordedToolCall) string {
	if len(got) == 0 {
		return "(no tool calls)"
	}

	names := make([]string, len(got))
	for i, call := range got {
		names[i] = call.name
	}

	return "[" + strings.Join(names, ", ") + "]"
}

// stepExpectation is what an agent step's assert: lets the MODEL be told
// about while it can still act: its files: (a deliverable) and its
// tool_calls: (a procedure), under nudge: true. Off — the zero value, and
// every step that did not opt in — nothing is owed early and every method is
// a no-op, so the assert stays the silent post-hoc judge assertAgentResponse
// makes of it.
//
// stdout: and verdict: are deliberately absent: they name a conclusion, and a
// model told the conclusion satisfies the assert without the assert having
// tested anything. config.validateAssertNudge refuses the combination at load.
type stepExpectation struct {
	files     assertFilesExpectation
	toolCalls []config.ExpectedToolCall
	nudge     bool
}

// newStepExpectation reads the contract off a step. dir and agentDir are what
// newAssertFilesExpectation takes them for.
func newStepExpectation(assert *config.Assert, dir, agentDir string) stepExpectation {
	if assert == nil || !assert.Nudge {
		return stepExpectation{}
	}

	return stepExpectation{
		files:     newAssertFilesExpectation(assert, dir, agentDir),
		toolCalls: assert.ToolCalls,
		nudge:     true,
	}
}

// owed reports what the step still owes right now — every unmet files: entry
// (as the reason, "x does not exist") and every tool_calls: entry not yet
// matched against trajectory (as its name) — and the ONE message the model is
// told about all of it. Both empty when the step opted out or owes nothing.
//
// One message rather than one per field: told one thing at a time, a model
// pays a turn per obligation to learn what one message could have said —
// the same reason the files nudge names every missing file at once.
func (e stepExpectation) owed(trajectory []recordedToolCall) (unmet []string, message string) {
	if !e.nudge {
		return nil, ""
	}

	files := e.files.unmet()
	shape := e.files.shapeUnmet()

	var calls []string

	for _, expected := range e.toolCalls[matchToolCallPrefix(e.toolCalls, trajectory):] {
		calls = append(calls, expected.Name)
	}

	if len(files) == 0 && len(shape) == 0 && len(calls) == 0 {
		return nil, ""
	}

	var parts []string

	if len(files) > 0 {
		parts = append(parts, e.files.nudge(files))
	}

	if len(shape) > 0 {
		parts = append(parts, e.files.shapeNudge(shape, len(files) > 0))
	}

	if len(calls) > 0 {
		parts = append(parts, assertToolCallsNudge(calls, len(files) > 0 || len(shape) > 0))
	}

	owedAll := make([]string, 0, len(files)+len(shape)+len(calls))
	owedAll = append(owedAll, files...)
	owedAll = append(owedAll, shape...)
	owedAll = append(owedAll, calls...)

	return owedAll, strings.Join(parts, " ")
}

// bringHomeWith names how the files check reaches a container's deferred writes.
func (e stepExpectation) bringHomeWith(bring func() error) {
	if e.files.home != nil {
		e.files.home.bring = bring
	}
}

// copyOutWith has the checks read a copy of just the files they name, made by copy each time they look, for a step whose outputs stay on its worker; the returned func removes the last copy.
func (e stepExpectation) copyOutWith(copyOut func() (string, error)) func() {
	if e.files.home == nil {
		return func() {}
	}

	e.files.home.copy = copyOut

	return e.files.home.forget
}

// assertedFiles are the paths an assert reads from the step's outputs, files: then shape: in sorted order.
func assertedFiles(assert *config.Assert) []string {
	if assert == nil {
		return nil
	}

	return slices.Concat(assert.Files, slices.Sorted(maps.Keys(assert.Shape)))
}

// upFrom is the way back to the step's directory from dir:, where a container agent's commands start.
func upFrom(dir string) string {
	clean := path.Clean(filepath.ToSlash(dir))
	if dir == "" || clean == "." {
		return ""
	}

	return strings.Repeat("../", strings.Count(clean, "/")+1)
}

// assertDir is where an assert reads the files it names: the step's directory, or a copy of just those files when the step's outputs stay on its worker (steps#412). done removes the copy.
func assertDir(ctx context.Context, runner shell.Runner, step config.Step, spaceDir string) (dir string, done func(), err error) {
	files := assertedFiles(step.Assert)
	if len(files) == 0 || !shell.HoldsOutputs(runner) {
		return spaceDir, func() {}, nil
	}

	dir, err = shell.CopyOut(ctx, runner, upFrom(step.Dir), files)

	return dir, func() { _ = os.RemoveAll(dir) }, err //nolint:wrapcheck // CopyOut names the file
}

// mismatch is what the post-hoc check would report now, files first since a missing deliverable outranks a skipped step, in the post-hoc wording so an operator reads one sentence whichever path reached the failure.
func (e stepExpectation) mismatch(trajectory []recordedToolCall) error {
	if !e.nudge {
		return nil
	}

	err := e.files.mismatch()
	if err != nil {
		return err
	}

	err = e.files.shapeMismatch()
	if err != nil {
		return err
	}

	if len(e.toolCalls) == 0 {
		return nil
	}

	return matchToolCallTrajectory(e.toolCalls, trajectory)
}

// assertToolCallsNudge is what a model trying to finish without the calls its
// step declared is told: the names still owed, in order, and nothing else.
//
// Mechanical on purpose, where the files nudge argues. The files wording
// corrects a BELIEF (that the final message is the deliverable); a procedure
// gap has no belief behind it to correct. Names only, never arguments —
// naming a wanted argument value is dictating the call, the line
// config.validateAssertPinnedArgs already draws.
func assertToolCallsNudge(remaining []string, alsoFiles bool) string {
	opening := "This step declared tool calls it must make before it finishes"
	if alsoFiles {
		opening = "This step also declared tool calls it must make before it finishes"
	}

	return fmt.Sprintf("%s, and these have not been made yet, in this order: %s. Make them now, then finish.",
		opening, strings.Join(remaining, ", then "))
}

// assertFilesExpectation is a step's assert.files: contract bound to the
// directory it is checked in, so anything holding one can ask whether the
// step has delivered yet without also knowing where a step's outputs live.
//
// dir is the step's SPACE, not the agent's working directory: dir: may point
// the conversation somewhere inside the space, while assert.files: paths stay
// artifact-relative to the space itself.
//
// agentDir is where the model's OWN file tools resolve a relative path
// (step.Dir). It is the same directory unless dir: moved it, and when it did,
// a nudge naming a space-relative path names one the model's tools resolve
// somewhere else — so the nudge has to say what the paths are rooted in
// rather than send it to write the same file twice in the wrong place.
type assertFilesExpectation struct {
	files []string
	// shape is assert.shape: checked on the same files, in the same dir, so it rides the same expectation rather than duplicating dir/home/agentDir.
	shape    map[string]string
	dir      string
	agentDir string
	// home brings a container's deferred writes here before dir is read; shared by every copy, since the verdict tool holds one made before the container existed.
	home *homeward
}

// homeward is how the files check asks for the tree; bring is nil until a container defers its writes.
type homeward struct {
	bring func() error
	// copy, when set, replaces bring: the outputs stay on the step's worker, and the files the assert names are copied here into at, which the checks then read instead of the step's directory.
	copy func() (string, error)
	at   string
}

func (h *homeward) fetch() error {
	if h == nil {
		return nil
	}

	if h.copy != nil {
		h.forget()

		var err error

		h.at, err = h.copy()

		return err
	}

	if h.bring == nil {
		return nil
	}

	return h.bring()
}

// newAssertFilesExpectation reads the contract off a step. The zero value is
// the right answer for a step that declares none — unmet() is empty, so every
// caller's check is a no-op without any of them testing for it.
// forget removes the last copy made for a check.
func (h *homeward) forget() {
	if h != nil && h.at != "" {
		_ = os.RemoveAll(h.at)
		h.at = ""
	}
}

// checked is the directory the checks read: the last copy out of the container when the outputs stay there, else the step's own.
func (e assertFilesExpectation) checked() string {
	if e.home != nil && e.home.at != "" {
		return e.home.at
	}

	return e.dir
}

func newAssertFilesExpectation(assert *config.Assert, dir, agentDir string) assertFilesExpectation {
	if assert == nil || (len(assert.Files) == 0 && len(assert.Shape) == 0) {
		return assertFilesExpectation{}
	}

	return assertFilesExpectation{files: assert.Files, shape: assert.Shape, dir: dir, agentDir: agentDir, home: &homeward{}}
}

// unmet reports the entries not satisfied right now — nothing when the step
// declares none, or when every one of them is on disk.
//
// It is the same check assertAgentResponse makes when the conversation is
// over, asked EARLY: while the model can still act on the answer. A step's
// declared files are the one part of its contract a model can be wrong about
// silently — it can believe it delivered, say so in its final message, and be
// telling the truth about its intent while the pipeline has nothing to carry
// forward. Everything downstream reads files.
func (e assertFilesExpectation) unmet() []string {
	// A failed fetch is reported by the step's own at the end; here it only risks one needless nudge.
	_ = e.home.fetch()

	return config.AssertFilesMismatches(e.files, e.checked())
}

// mismatch is the unmet contract as the error the post-hoc check reports, or
// nil when the step owes nothing. Shared with assertAgentResponse rather than
// reworded, so an operator reads the same sentence whichever path reached the
// failure.
func (e assertFilesExpectation) mismatch() error {
	// No claim about files that never arrived: blameUnmet would restate infrastructure as the step failing, and the step's own Sync at the end reports the transfer.
	if e.home.fetch() != nil {
		return nil //nolint:nilerr // a failed fetch is the step's to report, not this file check's
	}

	//nolint:wrapcheck // the config package owns this message; rewording it here is the bug
	return config.AssertFilesMismatch(e.files, e.checked())
}

// nudge is what THIS step's model is told about its unmet entries: the shared
// wording, plus — when dir: moved the model's working directory out from under
// the paths — where to actually write them.
//
// Naming a space-relative path to a model whose tools resolve against dir: is
// worse than saying nothing: told "answer/reply.md does not exist" under
// `dir: answer`, a model writes <space>/answer/answer/reply.md, the assert
// stays unmet, and every remaining chance is spent on the same mistake. So
// the paths are re-expressed against the directory the model's own write_file
// resolves from, which is the one it can act on.
func (e assertFilesExpectation) nudge(unmet []string) string {
	text := assertFilesNudge(unmet)
	if e.agentDir == "" || e.agentDir == e.dir {
		return text
	}

	return text + " " + e.whereToWrite(e.files)
}

// rootFromAgentDir spells the step's directory from where the model works, never as a path on this machine: a containerized agent has no such path, and one on the host learns nothing from the operator's layout.
func (e assertFilesExpectation) rootFromAgentDir() string {
	rel, _ := filepath.Rel(e.agentDir, e.dir) // both absolute, so it cannot fail

	return filepath.ToSlash(rel)
}

// whereToWrite translates the declared paths into the model's own frame.
//
// A path that lands outside the working directory has no such translation:
// write_file confines itself to dir (tree.ResolveWritePath), so the model
// genuinely cannot reach it and being told to try would waste its remaining
// chances. It is told where the paths are rooted instead — a shell command
// can still get there, and if nothing can, the step is misconfigured and the
// failure should read like one.
func (e assertFilesExpectation) whereToWrite(paths []string) string {
	relative := make([]string, 0, len(paths))

	for _, file := range paths {
		rel, err := filepath.Rel(e.agentDir, filepath.Join(e.dir, file))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Sprintf("Those paths are relative to %s (from your working directory), which is not your working directory.", e.rootFromAgentDir())
		}

		relative = append(relative, rel)
	}

	return fmt.Sprintf("Your working directory is not what those paths are relative to — from where you are, write them as: %s.",
		strings.Join(relative, ", "))
}

// shapeUnmet reports the assert.shape: entries not satisfied right now — the
// same early check assertAgentResponse makes post-hoc, asked while the model
// can still rewrite the file. A file can pass files: (it exists, non-empty)
// and fail here, which is the whole reason shape exists.
func (e assertFilesExpectation) shapeUnmet() []string {
	if len(e.shape) == 0 {
		return nil
	}

	_ = e.home.fetch() // a failed fetch is the step's own to report; here it risks one needless nudge.

	return config.AssertShapeMismatches(e.shape, e.checked())
}

// shapeMismatch is the unmet shape contract as the post-hoc error, or nil when
// every declared file is the right shape. Shared with assertAgentResponse so
// an operator reads the same sentence whichever path reached the failure.
func (e assertFilesExpectation) shapeMismatch() error {
	if len(e.shape) == 0 {
		return nil
	}

	if e.home.fetch() != nil {
		return nil //nolint:nilerr // a failed fetch is the step's to report, not this shape check's
	}

	//nolint:wrapcheck // the config package owns this message; rewording it here is the bug
	return config.AssertShapeMismatch(e.shape, e.checked())
}

// shapeNudge is what the model is told about a file that is present but the
// wrong shape: the mismatches, and WHY. A later step reads the file as that
// exact structure, so a close-but-wrong one (an object where a bare array was
// owed) strands the run the same way a missing file would — and like the files
// nudge, naming the reason is the correction.
func (e assertFilesExpectation) shapeNudge(unmet []string, alsoFiles bool) string {
	opening := "This step declared the SHAPE its JSON output must have, and it does not match"
	if alsoFiles {
		opening = "This step also declared the SHAPE its JSON output must have, and it does not match"
	}

	text := fmt.Sprintf("%s: %s. A later step reads these files as that exact shape, so a close-but-wrong structure strands the run the same way a missing file would. Rewrite them in the declared shape, then finish.",
		opening, strings.Join(unmet, "; "))
	if e.agentDir == "" || e.agentDir == e.dir {
		return text
	}

	paths := make([]string, 0, len(e.shape))
	for path := range e.shape {
		paths = append(paths, path)
	}

	sort.Strings(paths)

	return text + " " + e.whereToWrite(paths)
}

// assertFilesNudge is what a model trying to finish without its declared
// files is told.
//
// It names the paths and then names the REASON, because the reason is what
// the failure this exists for got wrong: a model that answers in its final
// message has not been lazy, it has misunderstood who is reading. Telling it
// "a later step reads these files, your message reaches nobody" corrects the
// belief; telling it "write the file" only corrects one instance of it.
//
// Deliberately not a tool result: there is no call to answer, and dressing
// one up would put words in the model's mouth about a tool it never invoked.
func assertFilesNudge(unmet []string) string {
	return fmt.Sprintf(
		"You are trying to finish, but this step declared files it must leave behind and they are not there: %s. "+
			"Your final message is not the deliverable — a later step of this pipeline reads these files, "+
			"and text you write in this conversation reaches nobody. "+
			"Write them now using the tools you have, then finish.",
		strings.Join(unmet, "; "))
}
