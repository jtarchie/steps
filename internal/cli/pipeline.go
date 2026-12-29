package cli

// Uploading rather than pointing at a file, because what was wrong with a daemon that reads paths is all identity: process-wide vars, a name that was a filename, bytes somebody else had to deliver, and a change that applied because a file moved rather than because anybody asked (docs/web.md).

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/web"
)

// PipelineCmd groups the verbs that tell a daemon what to serve.
type PipelineCmd struct {
	Set     PipelineSetCmd     `cmd:"" help:"upload a pipeline's configuration to a daemon"`
	List    PipelineListCmd    `cmd:"" default:"withargs"                                          help:"what the daemon is serving"`
	Get     PipelineGetCmd     `cmd:"" help:"print the configuration the daemon is serving"`
	Destroy PipelineDestroyCmd `cmd:"" help:"forget a pipeline and everything recorded under it"`
	Pause   PipelinePauseCmd   `cmd:"" help:"stop polling, admitting and triggering this pipeline"`
	Unpause PipelineUnpauseCmd `cmd:"" help:"let it run again"`
	Rename  PipelineRenameCmd  `cmd:"" help:"give a pipeline a new name, keeping its history"`
}

// TargetFlags is which daemon a verb talks to. No login and no saved targets, because there is nothing to log in to when the daemon binds the loopback this defaults to; a daemon that does ask takes its credentials from this URL's userinfo, which is a string an operator can keep in a password manager and a script can keep in one variable.
type TargetFlags struct {
	Target string `default:"http://127.0.0.1:8088" env:"STEPS_TARGET" help:"the steps web daemon to talk to, optionally http://user:password@host" name:"target"`
}

// Validate is kong's hook, so a bad target is refused before a verb's other checks; newDaemonClient repeats it for the verbs whose --target is not TargetFlags.
func (f TargetFlags) Validate() error {
	return checkTarget(f.Target)
}

// PipelineNameFlag is which pipeline on that daemon a verb is about.
type PipelineNameFlag struct {
	Pipeline string `help:"the pipeline's name on the daemon" name:"pipeline" short:"p"`
}

// PipelineSetCmd uploads a configuration, which is the only way a served pipeline changes.
type PipelineSetCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	VarFlags         `embed:""`
	Config           string `help:"the pipeline YAML to upload" name:"config" required:"" short:"c" type:"path"`
	// The prompt exists because a set is a deploy, and a deploy nobody looked at is the file watcher this command replaced.
	NonInteractive bool `help:"do not show a diff or ask; apply it"                                        name:"non-interactive" short:"n"`
	Pause          bool `help:"pause the pipeline as part of the set, so it serves nothing until unpaused" name:"pause"`
}

// Run substitutes, bundles, diffs, asks, and uploads.
func (p *PipelineSetCmd) Run(streams Streams) error {
	out := streams.Out

	name := p.Pipeline
	if name == "" {
		name = config.Slugify(p.Config)
	}

	valid, err := namedPipeline(name, "pipeline set")
	if err != nil {
		return err
	}

	// Substituted and parsed HERE, so the daemon receives the substituted text (stored in the revision, printed in the confirm diff, returned by `pipeline get`), and the parse is what resolves the includes that travel with it.
	cfg, err := p.Load(p.Config, name, config.WithRulesLeftToTheDaemon())
	if err != nil {
		return err
	}

	// The parsed config's own source, not a second read: two reads of one path have no ordering between them, so an editor saving in the window uploads bytes nobody validated.

	return p.upload(streams.In, out, valid, cfg.Revision.Source, cfg.Revision.Includes)
}

// namedPipeline refuses a name before it is concatenated into a URL: "#" truncates the path into a fragment nobody sends and "?" into a query, so `-p prod#old` asked the daemon about `prod` — which for destroy is the wrong pipeline, irrecoverably.
func namedPipeline(name, verb string) (pipelineName, error) {
	if name == "" {
		return "", fmt.Errorf("steps %s needs -p <name>", verb)
	}

	err := config.ValidPipelineName(name)
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	return pipelineName(name), nil
}

// upload is the half that talks to the daemon: read what it serves, diff,
// ask, and send the sha that diff was against.
func (p *PipelineSetCmd) upload(in io.Reader, out io.Writer, name pipelineName, source string, includes map[string]string) error {
	client, err := newDaemonClient(p.Target)
	if err != nil {
		return err
	}

	current, err := client.get(name)
	if err != nil {
		return err
	}

	if current.Present && current.Config.Source == source && maps.Equal(convertIncludes[string](current.Config.Includes), includes) {
		sayf(out, "unchanged: %s is already serving this configuration (%s)\n", name, shortConfig(current.Config.SHA))

		// Separately and after, because the pipeline already exists: the window --pause closes is a new pipeline's first poll.
		if p.Pause {
			return client.pause(name, "pause")
		}

		return nil
	}

	err = p.confirmFrom(in, out, string(name), current, source, includes)
	if err != nil {
		return err
	}

	from, err := filepath.Abs(p.Config)
	if err != nil {
		from = p.Config
	}

	result, err := client.set(name, web.SetRequest{
		Source:       source,
		Includes:     convertIncludes[[]byte](includes),
		ExpectSHA:    current.Config.SHA,
		ExpectAbsent: current.absent(),
		From:         from,
		Pause:        p.Pause,
	})
	if err != nil {
		return err
	}

	sayf(out, "%s: %s is now serving %s\n", setVerb(result), name, shortConfig(result.SHA))
	sayUnfenced(out, result.Unfenced)
	sayBringsHome(out, result.BringsHome)

	return nil
}

func setVerb(result web.SetResult) string {
	switch {
	case result.Repaired:
		return "repaired"
	case result.Created:
		return "created"
	default:
		return "updated"
	}
}

// confirmFrom shows what would change and asks, unless told not to.
func (p *PipelineSetCmd) confirmFrom(in io.Reader, out io.Writer,
	name string, current Held, source string, includes map[string]string,
) error {
	if p.NonInteractive {
		return nil
	}

	switch {
	case current.Broken != "":
		sayf(out, "%s is not being served (%s); this set will repair it.\n", name, current.Broken)
	case !current.Present && p.Pause:
		sayf(out, "%s is new to this daemon; it will be created paused.\n", name)
	case !current.Present:
		sayf(out, "%s is new to this daemon; it will be created and start running.\n", name)
	default:
		_, _ = fmt.Fprint(out, diffSource(current.Config.Source, source))
		_, _ = fmt.Fprint(out, diffIncludes(convertIncludes[string](current.Config.Includes), includes))
		_, _ = fmt.Fprint(out, forgottenBySet(current, source))
	}

	return askFrom(in, out, "apply configuration?", "not applied")
}

// forgottenBySet names the jobs and resources this set stops declaring, because adopting it deletes what was recorded under them (store.Pruning.RetireAbsent) and a diff line reading "- name: deploy" does not say so. Only the names are read, never a load: a pipeline leaning on this daemon's default-model or type defaults does not validate here, and the warning would vanish. Empty when either side is not YAML, which the daemon refuses.
func forgottenBySet(current Held, source string) string {
	type entries []struct {
		Name string `yaml:"name"`
	}

	type declared struct {
		Jobs      entries `yaml:"jobs"`
		Resources entries `yaml:"resources"`
	}

	var before, after declared

	err := errors.Join(yaml.Unmarshal([]byte(current.Config.Source), &before), yaml.Unmarshal([]byte(source), &after))
	if err != nil {
		return ""
	}

	var gone []string

	for _, kind := range []struct {
		label         string
		before, after entries
	}{{"job ", before.Jobs, after.Jobs}, {"resource ", before.Resources, after.Resources}} {
		for _, entry := range kind.before {
			if !slices.Contains(kind.after, entry) {
				gone = append(gone, kind.label+entry.Name)
			}
		}
	}

	if len(gone) == 0 {
		return ""
	}

	return "no longer declared, so everything recorded under them (runs, caches, versions) is deleted: " + strings.Join(gone, ", ") + "\n"
}

// The includes are as much of a deploy as the YAML is — a run_file: decides what a step executes — so an edit that only moved one of them was shown a pipeline reported as unchanged, and confirmed on that.
func diffIncludes(before, after map[string]string) string {
	var out strings.Builder

	for _, path := range slices.Sorted(maps.Keys(after)) {
		old, had := before[path]

		switch {
		case !had:
			fmt.Fprintf(&out, "+ %s (%d bytes, newly included)\n", path, len(after[path]))
		case old != after[path]:
			fmt.Fprintf(&out, "~ %s (%d bytes, was %d)\n", path, len(after[path]), len(old))
		}
	}

	for _, path := range slices.Sorted(maps.Keys(before)) {
		if _, kept := after[path]; !kept {
			fmt.Fprintf(&out, "- %s (no longer included)\n", path)
		}
	}

	return out.String()
}

func convertIncludes[To, From ~string | ~[]byte](includes map[string]From) map[string]To {
	converted := make(map[string]To, len(includes))
	for path, content := range includes {
		converted[path] = To(content)
	}

	return converted
}

// askFrom is the one confirmation both destructive verbs read, so a closed stdin is a no rather than a crash in one of them and a crash in the other.
func askFrom(in io.Reader, out io.Writer, question, refusal string) error {
	_, _ = fmt.Fprint(out, question+" [y/N] ")

	// An invocation handed no stdin is one with nobody to answer, which is a closed stdin.
	if in == nil {
		return errors.New(refusal)
	}

	var answer string

	_, err := fmt.Fscanln(in, &answer)
	if err != nil && !errors.Is(err, io.EOF) {
		answer = ""
	}

	if !strings.EqualFold(strings.TrimSpace(answer), "y") {
		return errors.New(refusal)
	}

	return nil
}

// A whole-line walk rather than an LCS, because the only question here is whether the change you made is the change being sent — a repository is what `git diff` is for.
func diffSource(before, after string) string {
	// Silence rather than "the same lines, reordered", which is what an include-only edit used to be told about a file it had not touched.
	if before == after {
		return ""
	}

	old := strings.Split(before, "\n")
	next := strings.Split(after, "\n")

	var out strings.Builder

	for _, line := range old {
		if !slices.Contains(next, line) {
			fmt.Fprintf(&out, "- %s\n", line)
		}
	}

	for _, line := range next {
		if !slices.Contains(old, line) {
			fmt.Fprintf(&out, "+ %s\n", line)
		}
	}

	if out.Len() == 0 {
		return "the same lines, reordered\n"
	}

	return out.String()
}

// PipelineListCmd is what the daemon holds.
type PipelineListCmd struct {
	TargetFlags `embed:""`
}

// Run prints one row per served pipeline.
func (p *PipelineListCmd) Run(streams Streams) error {
	out := streams.Out

	client, err := newDaemonClient(p.Target)
	if err != nil {
		return err
	}

	rows, err := client.list()
	if err != nil {
		return err
	}

	if len(rows) == 0 {
		sayf(out, "no pipelines set on %s — upload one with: steps pipeline set -c pipeline.yml\n", client.target)

		return nil
	}

	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "PIPELINE\tJOBS\tCONFIG\tSTATE\tSET FROM\tSET BY")

	for _, row := range rows {
		from := row.From
		if from == "" {
			from = "-"
		}

		_, _ = fmt.Fprintf(writer, "%s\t%d\t%s\t%s\t%s\t%s\n", row.Name, row.Jobs, shortConfig(row.SHA), servedState(row), from, setBy(row, time.Now()))
	}

	err = flush(writer)
	if err != nil {
		return err
	}

	// A report, not a failure: the list succeeded, and /api/pipelines is the form a script reads.
	for _, row := range rows {
		if row.Broken != "" {
			sayf(out, "%s is not being served: %s\n", row.Name, row.Broken)
		}
	}

	return nil
}

func servedState(row web.PipelineSummary) string {
	switch {
	case row.Broken != "":
		return "broken"
	case row.Paused:
		return "paused"
	default:
		return "running"
	}
}

// setBy is "who, when", plus the last rename. Unknown and open access are different answers: one was never recorded, the other was recorded as nobody signed in.
func setBy(row web.PipelineSummary, now time.Time) string {
	said := "unknown"
	if row.SetByKnown {
		said = actorWord(row.SetBy)
	}

	if !row.SetAt.IsZero() {
		said += ", " + ago(now, row.SetAt)
	}

	if !row.RenamedAt.IsZero() {
		said += " (renamed by " + actorWord(row.RenamedBy) + ", " + ago(now, row.RenamedAt) + ")"
	}

	return said
}

func actorWord(stored string) string {
	if stored == "" {
		return "open access (nobody signed in)"
	}

	return stored
}

// ago is the largest whole unit since then: a list is read for "recently or long ago", not to the second.
func ago(now, then time.Time) string {
	since := now.Sub(then)

	for _, unit := range []struct {
		name string
		size time.Duration
	}{{"day", 24 * time.Hour}, {"hour", time.Hour}, {"minute", time.Minute}, {"second", time.Second}} {
		if n := int(since / unit.size); n >= 1 {
			if n == 1 {
				return "1 " + unit.name + " ago"
			}

			return fmt.Sprintf("%d %ss ago", n, unit.name)
		}
	}

	return "just now"
}

// PipelineGetCmd prints what a daemon serves, which after a local edit is the only place that configuration still exists.
type PipelineGetCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
}

// Run prints the served source and names the files it carried.
func (p *PipelineGetCmd) Run(streams Streams) error {
	out := streams.Out

	name, err := namedPipeline(p.Pipeline, "pipeline get")
	if err != nil {
		return err
	}

	client, err := newDaemonClient(p.Target)
	if err != nil {
		return err
	}

	current, err := client.get(name)
	if err != nil {
		return err
	}

	if current.Broken != "" {
		return fmt.Errorf("%s holds %q and is not serving it: %s", client.target, name, current.Broken)
	}

	if !current.Present {
		return fmt.Errorf("%s is not serving a pipeline called %q", client.target, name)
	}

	_, _ = fmt.Fprint(out, current.Config.Source)

	for _, path := range slices.Sorted(maps.Keys(current.Config.Includes)) {
		content := current.Config.Includes[path]
		sayf(out, "\n# --- %s (%d bytes) ---\n%s", path, len(content), content)
	}

	return nil
}

// PipelineDestroyCmd forgets a pipeline and everything recorded under it.
type PipelineDestroyCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	NonInteractive   bool `help:"do not ask" name:"non-interactive" short:"n"`
}

// Run destroys the named pipeline.
func (p *PipelineDestroyCmd) Run(streams Streams) error {
	out := streams.Out

	name, err := namedPipeline(p.Pipeline, "pipeline destroy")
	if err != nil {
		return err
	}

	// Asked because it is not recoverable: history, versions and the merkle cache go with the row, and nothing here is a soft delete.
	if !p.NonInteractive {
		err = askFrom(streams.In, out, "destroy "+string(name)+", everything recorded under it, and its mcp logins?", "not destroyed")
		if err != nil {
			return err
		}
	}

	client, err := newDaemonClient(p.Target)
	if err != nil {
		return err
	}

	err = client.destroy(name)
	if err != nil {
		return err
	}

	sayf(out, "destroyed: %s\n", name)

	return nil
}

// PipelinePauseCmd throws the pipeline-level circuit breaker.
type PipelinePauseCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
}

// Run pauses the named pipeline.
func (p *PipelinePauseCmd) Run(streams Streams) error {
	return pauseVerb(streams.Out, p.Target, p.Pipeline, "pause")
}

// PipelineUnpauseCmd releases it.
type PipelineUnpauseCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
}

// Run unpauses the named pipeline.
func (p *PipelineUnpauseCmd) Run(streams Streams) error {
	return pauseVerb(streams.Out, p.Target, p.Pipeline, "unpause")
}

func pauseVerb(out io.Writer, target, pipeline, verb string) error {
	name, err := namedPipeline(pipeline, "pipeline "+verb)
	if err != nil {
		return err
	}

	client, err := newDaemonClient(target)
	if err != nil {
		return err
	}

	err = client.pause(name, verb)
	if err != nil {
		return err
	}

	sayf(out, "%sd: %s\n", verb, name)

	return nil
}

// PipelineRenameCmd moves a pipeline's identity, keeping its history.
type PipelineRenameCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	To               string `help:"the new name" name:"to" required:""`
}

// Run renames the named pipeline.
func (p *PipelineRenameCmd) Run(streams Streams) error {
	out := streams.Out

	name, err := namedPipeline(p.Pipeline, "pipeline rename")
	if err != nil {
		return err
	}

	err = config.ValidPipelineName(p.To)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	client, err := newDaemonClient(p.Target)
	if err != nil {
		return err
	}

	err = client.rename(name, p.To)
	if err != nil {
		return err
	}

	sayf(out, "renamed: %s is now %s\n", name, p.To)

	return nil
}
