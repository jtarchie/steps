package web

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
)

// runView is a whole run, assembled.
type runView struct {
	runview.Transcript
	// elided is the steps whose conversation this fold left unread (foldRun), by id: such a row has a body its Turns do not show.
	elided map[int64]bool
	// Changed marks, by step name, the steps whose content hash differs from
	// the last successful run of the same job — "changed", or "new" for a step
	// that run did not have — drawn on each step's own row. Empty when there
	// is no prior success to compare against.
	Changed map[string]string
	// Unreached is the job's top-level steps this run has not reached, PlanTotal its plan's length and PlanReached how many positions have a row; all empty when the run's configuration is no longer the one served (attachPlan).
	Unreached   []planStep
	PlanTotal   int
	PlanReached int
	// StepConfig is, by step id, where that step sits in the configuration the run executed: a config page URL with the step's anchor. A step attachStepConfig could not place has none.
	StepConfig map[int64]string
	// ComparedTo is the run Changed was computed against.
	ComparedTo string
	// Uncompared is a step that ran with no hash to compare on one side — a
	// failure before its node, a step the passing run chain-skipped, a run
	// recorded before failures published hashes. The drift line must not
	// claim no step's content moved when it could not look.
	Uncompared bool
	// ComparedConfig is the configuration THAT run executed, when it is not
	// the one this run executed. Empty when the two agree, because a line
	// saying the configuration changed after every run says nothing — the
	// question it answers is whether a job that started behaving differently
	// was given different instructions.
	ComparedConfig string
	// Ceilings is what each agent step was ALLOWED to spend, by step name,
	// empty when this run's configuration is no longer the one being served.
	//
	// Spend with nothing to read it against answers no question — $2.83 of
	// unlimited and $2.83 of $3 are the same number — and this is the page a
	// reader is standing on when a step dies against a ceiling.
	//
	// Gated on the sha rather than resolved from the run's OWN revision, which
	// would be the better answer and is not available: a revision stores its
	// source but not its include files, and internal/config loads from a path
	// only, so a run older than the last edit cannot be reconstructed. Showing
	// today's ceiling for it would be wrong in exactly the case the column is
	// consulted for, so it is withheld and said to be withheld.
	//
	// ponytail: the sha gate. The upgrade is recording the ceilings the step
	// ran under on its agent_usage row at the moment it spends them (they are
	// resolved and in hand in saveAgentUsage), which needs a schemaVersion
	// bump and deletes agentCeilings, ceilingFor, ConfigDrifted and both the
	// "config changed" and "unknown" states.
	Ceilings map[string]string
	// ConfigDrifted is why Ceilings is empty: this run opened against a
	// configuration that is no longer loaded.
	ConfigDrifted bool
	// MCP is the mcp servers each agent step was granted, by agent name, and MCPServers every one of them once; both empty under the same gate as Ceilings.
	MCP        map[string][]mcpGrantView
	MCPServers []string
	// Usage is what this run's agent steps spent, in step order, each row drawn on the step it joins to (StepUsage).
	Usage []store.AgentUsage
	// Placements is what the machines this run's placed steps ran on said about themselves, each drawn on the step it joins to (StepPlacements).
	//
	// ponytail: a usage or placement row that joins to no step in the transcript is not drawn anywhere. Every step publishes its start before it can be placed, so none is expected; if one turns up, draw the leftovers beside the run's own notes.
	Placements []store.Placement
}

// Spend rolls this run's agent usage up for the page header.
type spendSummary struct {
	Tokens    int
	Cached    int
	Truncated int
	// USD is what the run cost, summed over the steps that reported a price.
	// Zero when nothing did, which is not the same as free — see Priced.
	USD float64
	// Unpriced is how many of those steps reported no price at all. A run
	// mixing a CLI agent with hosted ones has both kinds, and a total that
	// covers only some of its steps must SAY so — the same rule
	// store.RunCostTotals follows for the terminal report.
	Unpriced int
}

// Priced reports whether any step of this run reported a dollar figure.
//
// Only a CLI-backed agent does: it meters itself and prints the number when it
// exits, while every HTTP path reports tokens and leaves pricing to whoever
// knows the rate card. A run with none must say "unpriced" rather than
// "$0.00", which would read as free.
func (s spendSummary) Priced() bool { return s.USD > 0 }

// Cost renders the run's price, marked partial when some steps reported none —
// "$0.42+3?" is a bill for three of six steps, and presenting it as the whole
// one is the confidently-wrong number this column exists to avoid.
func (s spendSummary) Cost() string {
	rendered := FormatUSD(s.USD)
	if s.Unpriced > 0 {
		rendered += fmt.Sprintf("+%d?", s.Unpriced)
	}

	return rendered
}

// CachePercent is the share of tokens the provider served from cache.
//
// The number prompt caching reports about itself, and the only place the
// feature is observable at all: the requests carry their headers either way.
func (s spendSummary) CachePercent() int {
	if s.Tokens <= 0 {
		return 0
	}

	return s.Cached * 100 / s.Tokens
}

// Spend summarises what this run's agent steps cost.
func (r runView) Spend() spendSummary { return summarize(r.Usage) }

// ContainerSpend is what every agent step under a container spent, drawn on the container's row: a matrix of sixteen agents otherwise says its cost only sixteen rows down, folded.
func (r runView) ContainerSpend(step *stepView) spendSummary {
	var spent []store.AgentUsage

	var walk func(*stepView)
	walk = func(parent *stepView) {
		for _, child := range parent.Children {
			for _, usage := range r.StepUsage(child) {
				spent = append(spent, usage.AgentUsage)
			}

			walk(child)
		}
	}
	walk(step)

	return summarize(spent)
}

func summarize(usage []store.AgentUsage) spendSummary {
	var summary spendSummary

	for _, step := range usage {
		summary.Tokens += step.Total
		summary.Cached += step.Cached

		if step.CostUSD != nil {
			summary.USD += *step.CostUSD
		} else {
			summary.Unpriced++
		}

		if truncatedFinish(step.FinishReason) {
			summary.Truncated++
		}
	}

	return summary
}

// HasSpend keeps the head's spend total off a run that never called a model.
func (r runView) HasSpend() bool { return len(r.Usage) > 0 }

// truncatedFinish reports a response cut off by the model's output limit
// rather than by having finished.
//
// Worth singling out because it is indistinguishable from a short answer
// otherwise, and a truncated verdict or JSON body wastes every step
// downstream of it.
func truncatedFinish(reason string) bool {
	return strings.EqualFold(reason, "length") || strings.EqualFold(reason, "max_tokens")
}

// Truncated reports whether this step's last response was cut off.
func (u usageView) Truncated() bool { return truncatedFinish(u.FinishReason) }

// usageView is one agent step's spend as the template reads it.
type usageView struct {
	store.AgentUsage
	// StepFailed is whether the step this spend belongs to ended failed,
	// which finish_reason cannot say. See FailedAfter.
	StepFailed bool
	// Ceiling is what this step was allowed to spend, rendered as the dials
	// table renders it, empty when the step's agent declared none.
	Ceiling string
	// CeilingKnown is whether Ceiling was resolved at all. An empty Ceiling
	// with this false is UNKNOWN, not uncapped — see runView.ceilingFor for
	// why the two must not share a spelling.
	CeilingKnown bool
}

// FailedAfter reports a step that failed after the request this row describes
// succeeded — the case where the finish column and the run contradict.
//
// finish_reason is the PROVIDER's word about the last request that completed,
// and for a cli agent it is the last INVOCATION's. A step whose first message
// finished cleanly and then died against a pooled ceiling — max_turns: and
// budget: usd do not reset at a message boundary — records "success" on a step
// that failed, and the page drew it verbatim beside a failed run.
//
// Annotated rather than overwritten. The reason is a fact about a request;
// replacing it with steps' verdict on the step would put two vocabularies in
// one column and lose the only record of how the model actually stopped.
// Only when there IS a reason: a provider that reported nothing gets a row of
// zeros on purpose (see saveAgentUsage), and a step killed by timeout: is the
// common producer of one. Annotating that empty cell drew a dangling " — step
// failed" under a tooltip quoting a provider word that was never said.
func (u usageView) FailedAfter() bool {
	return u.StepFailed && u.FinishReason != "" &&
		!u.Truncated() && !strings.EqualFold(u.FinishReason, "error")
}

// Cost renders this step's price, empty when nothing reported one — a blank
// cell rather than a zero, for the same reason the header says "unpriced".
func (u usageView) Cost() string {
	if u.CostUSD == nil {
		return ""
	}

	return FormatUSD(*u.CostUSD)
}

// CachePercent is this step's own cache hit rate.
func (u usageView) CachePercent() int {
	if u.Total <= 0 {
		return 0
	}

	return u.Cached * 100 / u.Total
}

// StepUsage is what this step spent, drawn on its own row.
func (r runView) StepUsage(step *stepView) []usageView {
	var rows []usageView

	for _, spent := range r.Usage {
		if !r.ownsUsage(step, spent) {
			continue
		}

		ceiling, known := r.ceilingFor(spent.StepName)
		rows = append(rows, usageView{AgentUsage: spent, StepFailed: step.Failed(), Ceiling: ceiling, CeilingKnown: known})
	}

	return rows
}

// StepMCP is the mcp servers this agent step was granted, drawn in its row.
func (r runView) StepMCP(step *stepView) []mcpGrantView {
	if step.Kind != "agent" {
		return nil
	}

	grants, _ := lookupByCellName(r.MCP, step.Name)

	return grants
}

// ownsUsage is owns, except that a node-less row (a hook's, a fix's) joins by the step id it recorded: a hook's row is named apart from the agent that spent, and a fix has no row of its own but its task's.
func (r runView) ownsUsage(step *stepView, spent store.AgentUsage) bool {
	if spent.NodeHash == "" && spent.StepID != 0 {
		return spent.StepID == step.ID
	}

	return r.owns(step, spent.StepIndex, spent.StepName, spent.NodeHash)
}

// StepPlacements is the machine this step ran on, drawn on its own row.
func (r runView) StepPlacements(step *stepView) []PlacementView {
	var rows []PlacementView

	for _, placed := range r.Placements {
		if r.owns(step, placed.StepIndex, placed.StepName, placed.NodeHash) {
			rows = append(rows, PlacementView{Placement: placed})
		}
	}

	return rows
}

// owns joins an agent_usage or run_placements row to the step it describes when no step id says which (see ownsUsage). (index, name) is not a step: every cell of an across:, member of an ensemble:, branch of an in_parallel: or race:, and the step a try: wraps is handed its block's index, and two may share a name. The node is what tells them apart — a step publishes the hash its rows were recorded under, a failed one included — so a hashed step owns exactly its node's rows, and a step with no hash (a hook, which is never hashed, or a failure that came before any node) owns the rows under its index and name that no hashed step claimed.
func (r runView) owns(step *stepView, index int, name, nodeHash string) bool {
	if step.Hash != "" {
		return nodeHash == step.Hash
	}

	if step.Skipped() || step.Index != index || step.Name != name {
		return false
	}

	for _, other := range r.Steps {
		if other.Hash != "" && other.Hash == nodeHash {
			return false
		}
	}

	return true
}

// StepHasBody is runview's answer plus what this page joins onto the row: a placed step with no output still has its machine to show.
func (r runView) StepHasBody(step *stepView) bool {
	return step.HasBody() || r.elided[step.ID] || len(r.StepUsage(step)) > 0 || len(r.StepPlacements(step)) > 0
}

// DefersBody reports a row whose body the page leaves to the step-body route (#433): a finished agent the page draws closed. A running one is out because the stream appends turns into its body, which must therefore be drawn; an id-less one (a run recorded before step ids) because its anchor is built on the index and can repeat, so a URL keyed on it could serve another step's body.
func (r runView) DefersBody(step *stepView) bool {
	return step.Kind == "agent" && step.ID != 0 && !step.Running() && !step.OpenByDefault()
}

// StepNotes is the step's notes as its body shows them: without the image note a run recorded before that note carried its parts (events.ImageNote), when it names exactly the image this step's placement recorded. The row header names that image, and the note was the second of three places a reader met it.
func (r runView) StepNotes(step *stepView) []runview.Note {
	placed := r.StepPlacements(step)

	notes := make([]runview.Note, 0, len(step.Notes))

	for _, note := range step.Notes {
		if !restatesImage(note.Text, placed) {
			notes = append(notes, note)
		}
	}

	return notes
}

func restatesImage(text string, placed []PlacementView) bool {
	if !strings.HasPrefix(text, "image: ") {
		return false
	}

	for _, placement := range placed {
		if placement.Image != "" && strings.HasSuffix(text, " → "+placement.Image) {
			return true
		}
	}

	return false
}

// StepHasDetail is runview's HasDetail over StepHasBody.
func (r runView) StepHasDetail(step *stepView) bool {
	return step.Container() || r.StepHasBody(step)
}

// ceilingFor is the spend ceiling of the step this spend row belongs to, and
// whether it could be resolved at all.
//
// Ceilings are the AGENT's (see agentCeilings), and agent_usage records a STEP
// name. Those agree for an ordinary step and disagree for an across: cell,
// which renames itself to "<agent> [k=v]" (config.nameCell) while still
// resolving through the same agent — so the coordinates are dropped and the
// agent asked again.
//
// The bool is the part that matters, and it is why an uncapped agent is IN the
// map with an empty value rather than absent from it. nameCell returns early
// when a cell's name: template references an axis, leaving a name that matches
// neither the agent nor the "[k=v]" shape, so a miss is always reachable. A
// miss and a known-uncapped agent are opposite answers, and collapsing them
// prints "uncapped" for a step that had a ceiling — on the run where that
// ceiling is why it died, which is the one run this column exists for.
func (r runView) ceilingFor(stepName string) (string, bool) {
	return lookupByCellName(r.Ceilings, stepName)
}

// lookupByCellName resolves stepName against m, falling back to the base
// agent name when stepName carries an across: cell's "<agent> [k=v]" naming
// (see nameCell) — shared by ceilingFor and dials.go's timeoutForStep,
// which answer the same "which agent does this row belong to" question
// against two differently-typed per-agent maps (a spend ceiling, a resolved
// timeout), so the cell-name rule is defined once rather than risking the
// two drifting apart the next time either changes.
func lookupByCellName[T any](m map[string]T, stepName string) (T, bool) {
	if v, known := m[stepName]; known {
		return v, true
	}

	if at := strings.LastIndex(stepName, " ["); at > 0 && strings.HasSuffix(stepName, "]") {
		v, known := m[stepName[:at]]

		return v, known
	}

	var zero T

	return zero, false
}

// PlacementView is one placed step's machine as the template reads it.
//
// Exported because `steps runs where` renders the same rows through it. Two
// spellings of "which machine" had already drifted: the CLI's copy never
// learned Volatile, so the terminal — where an operator debugging a placed
// step looks first — reported a tmpfs workdir as an ordinary disk.
type PlacementView struct {
	store.Placement
}

// Platform is what the worker reported itself to be.
func (p PlacementView) Platform() string { return p.GOOS + "/" + p.GOARCH }

// Sent is what actually crossed to reach this machine. A worker keeps what it
// receives, so a step whose inputs were already there honestly reads 0 B.
func (p PlacementView) Sent() string { return FormatBinaryBytes(p.BytesSent) }

// Received is what came back from it: the tree the step produced there. A
// worker keeps what it produces too, so this is the cost of a LOCAL reader
// wanting the bytes, not of the step having made them.
func (p PlacementView) Received() string { return FormatBinaryBytes(p.BytesReceived) }

// Disk is what the step's own volumes held on the worker, "-" where nothing weighed them: a worker that keeps no volumes is not one whose step wrote nothing.
func (p PlacementView) Disk() string {
	if p.VolumeBytes == nil {
		return "-"
	}

	return FormatBinaryBytes(*p.VolumeBytes)
}

// Identity is who the step ran as, blank when the worker did not say — never an
// invented 0, which would read as root.
func (p PlacementView) Identity() string {
	if p.UID == nil || p.GID == nil {
		return ""
	}

	return strconv.Itoa(*p.UID) + ":" + strconv.Itoa(*p.GID)
}

// Machine names the host, and the image if the step ran in a container on it.
func (p PlacementView) Machine() string {
	if p.Image == "" {
		return p.Address
	}

	return p.Address + " in " + p.ImageRef()
}

// ImageRef is the image the step named and the digest it resolved to there, shortened the way a commit is: enough to tell two pulls of one tag apart, with the whole digest in the store for whoever needs it.
func (p PlacementView) ImageRef() string {
	algorithm, hex, found := strings.Cut(p.ImageDigest, ":")
	// An image already named by digest (one a get fetched, or pinned by hand) says which bytes ran as written.
	if p.Image == "" || !found || len(hex) < shortDigest || strings.Contains(p.Image, "@") {
		return p.Image
	}

	return p.Image + "@" + algorithm + ":" + hex[:shortDigest]
}

const shortDigest = 12

// ShortImage is the image as a row header names it. A tag is short already and says more than its digest, so it is shown as written; an image pinned by digest is only that digest, 70-odd characters that once ran into the step's name, so it is cut the way Docker cuts an id. The whole reference rides the row's tooltip and the body's placement line.
func (p PlacementView) ShortImage() string {
	_, pinned, ok := strings.Cut(p.Image, "@")
	if !ok {
		return p.Image
	}

	_, hex, found := strings.Cut(pinned, ":")
	if !found || len(hex) < shortDigest {
		return p.Image
	}

	return "[" + hex[:shortDigest] + "]"
}

// mcpBlame finds the mcp server an error names. Two spellings, because internal/mcp writes two: a credential refusal names the server directly, and a dial failure names what it was connecting TO. Anything else is not an mcp failure and must not be decorated as one — a page that offers the same suggestion under every red run is one nobody reads.
var mcpBlame = regexp.MustCompile(`mcp(?:: connect to| server) "([^"]+)"`)

// MCPBlamed is the mcp server this run died on, or "" for a run that died of anything else. It exists because the reader asking whether a server is wired up arrives from a RED RUN, and until this link the answer lived on a tab they had to already know about.
func (r runView) MCPBlamed() string {
	found := mcpBlame.FindStringSubmatch(r.JobError)
	if found == nil {
		return ""
	}

	return found[1]
}

// mcpMissingTool is internal/agent's wording for a grant naming a tool the server does not expose — a server that answered, so the connection hint would send the reader to a green row.
var mcpMissingTool = regexp.MustCompile(`mcp server "([^"]+)" has no tool named "([^"]+)"`)

// missingTool is the server that answered and the tool it lacks.
type missingTool struct {
	Server string
	Tool   string
}

// MCPMissingTool is the tool the blamed server does not expose, or nil when the run died of something else: a tool name a server renamed is a configuration error, not a connection to go and check.
func (r runView) MCPMissingTool() *missingTool {
	found := mcpMissingTool.FindStringSubmatch(r.JobError)
	if found == nil {
		return nil
	}

	return &missingTool{Server: found[1], Tool: found[2]}
}

// Superseded reports a run a newer version replaced: its steps were stopped, none of them failed, and its head says what replaced it rather than where it broke.
func (r runView) Superseded() bool { return r.Run.Status == store.RunSuperseded }

// HeadError is the run's error when no failed step holds it: a failing step's error is what the job error IS (the plan wraps it and returns it), so it is read on the step and the head only names that step — but a run that died before any step failed (a pull, a placement, a resource check) has no row to carry it.
func (r runView) HeadError() string {
	for _, step := range r.Steps {
		if step.Error != "" && strings.Contains(r.JobError, step.Error) {
			return ""
		}
	}

	return r.JobError
}

// MCPBlamedOn reports whether the mcp hint belongs under this step's error: the innermost failure, when it is the error the run died of.
func (r runView) MCPBlamedOn(step *stepView) bool {
	if r.MCPBlamed() == "" || step.Error == "" || !strings.Contains(r.JobError, step.Error) {
		return false
	}

	inner := r.InnermostFailure()

	return inner != nil && inner.Key() == step.Key()
}

// buildRunView folds a run's ordered events into steps. See runview.Build.
func buildRunView(run store.RunRow, rows []store.RunEventRow, results map[string]store.NodeRow) runView {
	view := runView{Transcript: runview.Build(run, rows, results)}
	runview.GroupLoops(&view.Transcript)

	return view
}

// diffAgainst computes which steps differ, by content hash, between this run
// and a prior one. It is the merkle store answering "what is different about
// this run" directly: identical hashes mean identical content, so a step
// whose hash moved is a step whose inputs, command, or prompt moved.
//
// A name holds every hash the prior run showed under it, because ensemble
// members and in_parallel: branches can share one. Hooks are left out on both
// sides: they record no node, and an on_failure: hook is never in a green run.
// uncompared reports a row that ran without being compared — either side had
// no hash — so the page does not claim nothing moved having never looked.
func diffAgainst(current, prior runView) (map[string]string, bool) {
	priorHashes := hashesByName(prior)
	changed := map[string]string{}
	uncompared := false

	for _, step := range current.Steps {
		if step.Hook() || (step.Skipped() && step.Hash == "") {
			continue
		}

		before, existed := priorHashes[step.Name]
		if !existed {
			changed[step.Name] = "new"

			continue
		}

		if step.Hash == "" || len(before) == 0 {
			uncompared = true

			continue
		}

		if !before[step.Hash] {
			changed[step.Name] = "changed"
		}
	}

	return changed, uncompared
}

// hashesByName is every non-empty hash each non-hook step name showed in run,
// with a name present even when none of its rows had one.
func hashesByName(run runView) map[string]map[string]bool {
	hashes := map[string]map[string]bool{}

	for _, step := range run.Steps {
		if step.Hook() {
			continue
		}

		if hashes[step.Name] == nil {
			hashes[step.Name] = map[string]bool{}
		}

		if step.Hash != "" {
			hashes[step.Name][step.Hash] = true
		}
	}

	return hashes
}
