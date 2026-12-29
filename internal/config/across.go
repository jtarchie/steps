package config

// The across: modifier — run one step once per combination of values.

import (
	"bytes"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"go.yaml.in/yaml/v4"
)

// AcrossVar is one axis of a matrix: a variable name and the values it takes.
//
// The values come from exactly one of two places. values: is the static list,
// known when the pipeline is written. from_file: names a JSON file an earlier
// step produced, so the matrix's width is decided during the run — "review
// each of these findings", where nobody knew the findings when the pipeline
// was authored.
type AcrossVar struct {
	Var    string   `yaml:"var"`
	Values []string `yaml:"values,omitempty"`
	// FromFile is a workspace-relative path to a JSON array of strings, whose
	// first path component names the artifact holding it (`findings/items.json`
	// requires an artifact `findings` fetched or produced earlier in the plan —
	// the same rule dir: follows, checked by config.ValidateArtifactFlow).
	//
	// A file rather than a key in a store: the producing step already declares
	// the artifact in its outputs:, so the value travels the way every other
	// piece of inter-step data does, and there is nothing extra to opt into on
	// the writing side. Mutually exclusive with Values.
	FromFile string `yaml:"from_file,omitempty"`
	// MaxInFlight is how many of this variable's values run at once, as Concourse's: a value holds its place until every combination under it has finished. Never hashed: like the step's own, it changes how many cells run at once and not which.
	MaxInFlight InFlight `yaml:"max_in_flight,omitempty"`
}

// InFlight is a variable's max_in_flight:, zero when unset.
type InFlight int

// InFlightAll is `max_in_flight: all`.
const InFlightAll InFlight = -1

// UnmarshalYAML refuses a written 0, which would otherwise read as unset.
func (f *InFlight) UnmarshalYAML(node *yaml.Node) error {
	if node.Value == "all" {
		*f = InFlightAll

		return nil
	}

	var limit int

	err := node.Decode(&limit)
	if err != nil || limit < 1 {
		return fmt.Errorf("line %d: across max_in_flight is %q; it must be all, or how many of the variable's values run at once (1 or more)", node.Line, node.Value)
	}

	*f = InFlight(limit)

	return nil
}

// AcrossWidths is how many values each axis takes, with the from_file: ones read this run in runtime.
func AcrossWidths(step Step, runtime map[string][]string) []int {
	widths := make([]int, len(step.Across))

	for i, axis := range step.Across {
		widths[i] = len(axis.Values)
		if axis.Runtime() {
			widths[i] = len(runtime[axis.Var])
		}
	}

	return widths
}

// AcrossLimits is each axis's max_in_flight:, 0 for no limit, or nil when no axis sets one and only the step's own applies. Once any axis is limited the others run one value at a time, Concourse's default.
func (s Step) AcrossLimits() []int {
	if !slices.ContainsFunc(s.Across, func(axis AcrossVar) bool { return axis.MaxInFlight != 0 }) {
		return nil
	}

	limits := make([]int, len(s.Across))
	for i, axis := range s.Across {
		limits[i] = max(1, int(axis.MaxInFlight))
		if axis.MaxInFlight == InFlightAll {
			limits[i] = 0
		}
	}

	return limits
}

// CellsInFlight is the most cells this matrix can run at once when its axes are widths wide: the axes' limits multiplied, as Concourse documents, and never above the step's own max_in_flight:.
func (s Step) CellsInFlight(widths []int) int {
	limits := s.AcrossLimits()
	if limits == nil {
		return max(1, s.MaxInFlight)
	}

	cells := 1

	for i, limit := range limits {
		width := widths[i]
		if limit > 0 {
			width = min(width, limit)
		}

		cells = min(cells*max(1, width), MaxAcrossCells)
	}

	if s.MaxInFlight > 0 {
		cells = min(cells, s.MaxInFlight)
	}

	return cells
}

// Runtime reports whether this axis takes its values from a file an earlier
// step wrote, rather than from the pipeline text.
func (a AcrossVar) Runtime() bool {
	return a.FromFile != ""
}

// SourceArtifact is the artifact a from_file: axis reads from: the path's
// first component, the way dir: names one. "" for a static axis.
//
// Defined here rather than in each consumer so the plan-time availability
// check (internal/workspace) and the run-time read (internal/pipeline) can
// never disagree about which artifact a path names.
func (a AcrossVar) SourceArtifact() string {
	if !a.Runtime() {
		return ""
	}

	cleaned := path.Clean(a.FromFile)
	if i := strings.Index(cleaned, "/"); i >= 0 {
		return cleaned[:i]
	}

	return cleaned
}

// HasRuntimeAxis reports whether any axis of step's matrix is file-valued,
// which is what makes the whole matrix un-expandable at load time.
func HasRuntimeAxis(step Step) bool {
	for _, axis := range step.Across {
		if axis.Runtime() {
			return true
		}
	}

	return false
}

// MaxAcrossItems bounds how many items one from_file: axis may expand to.
//
// The array is produced during the run, often by a model, so its length is not
// something the pipeline author reviewed. Each item becomes a cell with its own
// hash, workspace and possibly its own model call, so an unbounded array turns
// a typo upstream into an unbounded bill. Refusing with a message that says
// what to do beats discovering it halfway through.
const MaxAcrossItems = 1000

// MaxAcrossCells bounds the PRODUCT of a matrix's axes, which MaxAcrossItems
// alone does not: two model-written arrays each under the per-axis cap
// multiply to a million cells. Checked before any combination is built.
const MaxAcrossCells = 1000

// ExpandAcross renders an across: step into its cells: one step per
// combination of values, with `{{ .vars.<name> }}` substituted into the
// templatable fields, in row-major order over the axes as declared.
//
// The cells are SIBLINGS, not a sequence. Each is hashed and cached
// independently under the across block, which is what gives the headline
// property: changing one value in one axis re-runs only the cells that value
// appears in. Chaining them instead would mean a changed cell invalidated
// every cell before it, since a chain is identified by its leaf — which is
// exactly the whole-matrix re-run this exists to avoid.
//
// Cells run in declaration order rather than concurrently: they commonly share
// a workspace, and a matrix's value is mostly in not hand-maintaining the
// copies. Put an in_parallel: inside a cell if a cell's own work should
// overlap.
func ExpandAcross(label string, step Step) ([]Step, error) {
	return ExpandAcrossValues(label, step, nil)
}

// ExpandAcrossValues is ExpandAcross with the file axes already read: runtime
// maps each from_file: axis's var name to the values it took this run.
//
// Two entry points rather than one because the two happen at different times.
// A static matrix expands at load, so a malformed one costs a load rather than
// a run; a file axis cannot exist until the step that writes it has run, so it
// expands in internal/pipeline instead. Both share every rule below, which is
// what keeps a file-driven cell hashing identically to the static cell it is
// indistinguishable from.
func ExpandAcrossValues(label string, step Step, runtime map[string][]string) ([]Step, error) {
	err := validateAcrossAxes(label, step.Across)
	if err != nil {
		return nil, err
	}

	axes, err := resolveAxes(label, step.Across, runtime)
	if err != nil {
		return nil, err
	}

	// A collecting matrix turns axis values into directory names, so they get
	// the checks a name that becomes a path needs — for values: at load, for
	// from_file: here at dispatch, since the items are often model-authored.
	if collectsOutputs(step) {
		err = validateCollectedValues(label, axes)
		if err != nil {
			return nil, err
		}
	}

	err = checkCellCount(label, axes)
	if err != nil {
		return nil, err
	}

	combos := combinations(axes)

	// A parallelism: matrix renders one var no axis carries: count, the
	// matrix's own width. Render-only — identical in every cell, so folding
	// it into vars would stamp it into every cell's coordinates too.
	if step.Sharded() {
		count := strconv.Itoa(*step.Parallelism)
		for i := range combos {
			combos[i].count = count
		}
	}

	cells := make([]Step, 0, len(combos))
	parsed := templateCache{}

	// Every cell is rendered HERE, before any of them runs. That is what makes
	// a field reference an all-or-nothing check: an author's typo fails the
	// whole block loudly, rather than failing cell 7 of 40 after the first six
	// have already run.
	for _, combo := range combos {
		cell := step
		// Hooks stay on the matrix, which fires them once around every cell, as Concourse does.
		cell.Across, cell.Parallelism, cell.Hooks = nil, nil, Hooks{}

		err = renderCell(label, &cell, combo, parsed)
		if err != nil {
			return nil, err
		}

		cells = append(cells, cell)
	}

	return cells, nil
}

// acrossAxis is one resolved axis: its var name and the values it takes.
type acrossAxis struct {
	name   string
	values []string
}

// acrossCombo is one cell's coordinates: the values its template renders
// against, and the same values in axis DECLARATION order — the path a
// collecting matrix captures this cell's outputs under (see Step.OutputSubdir).
// vars alone cannot carry that, since a map has no order.
type acrossCombo struct {
	vars map[string]string
	segs []string
	// count is the one render-only var: substituted like vars but absent
	// from a cell's identity — its name suffix and capture path. Set only
	// under parallelism:, and cell-INVARIANT, which is why nameCell must not
	// count a reference to it as the author distinguishing the cells.
	count string
}

// staticAxes returns just the values: axes as resolved axes — what a matrix
// with a file axis can still have checked at load.
func staticAxes(vars []AcrossVar) []acrossAxis {
	axes := make([]acrossAxis, 0, len(vars))

	for _, v := range vars {
		if !v.Runtime() {
			axes = append(axes, acrossAxis{name: v.Var, values: v.Values})
		}
	}

	return axes
}

// resolveAxes substitutes the read values into any from_file: axis, leaving a
// static axis untouched. A file axis with nothing supplied is a programming
// error in the caller, not a config error — every run-time path reads every
// file axis before expanding — so it says so plainly rather than expanding to
// zero cells and looking like a matrix that ran.
func resolveAxes(label string, declared []AcrossVar, runtime map[string][]string) ([]acrossAxis, error) {
	axes := make([]acrossAxis, len(declared))

	for i, axis := range declared {
		if !axis.Runtime() {
			axes[i] = acrossAxis{name: axis.Var, values: axis.Values}

			continue
		}

		values, ok := runtime[axis.Var]
		if !ok {
			return nil, fmt.Errorf("%s: across var %q takes its values from %q, which was not read before expanding", label, axis.Var, axis.FromFile)
		}

		axes[i] = acrossAxis{name: axis.Var, values: values}
	}

	return axes, nil
}

func checkCellCount(label string, axes []acrossAxis) error {
	cells := 1
	for _, axis := range axes {
		// Once over the cap the exact figure no longer matters, and
		// multiplying on would overflow given enough axes.
		if cells > MaxAcrossCells {
			break
		}

		cells *= len(axis.values)
	}

	if cells > MaxAcrossCells {
		return fmt.Errorf("%s: across expands to %d cells, above the limit of %d; filter the lists where they are written, or split the matrix across steps",
			label, cells, MaxAcrossCells)
	}

	return nil
}

// combinations returns every combination of the axes' values, row-major: the
// LAST axis varies fastest, so `[go_version, package]` reads
// 1.25/agent, 1.25/pipeline, 1.26/agent, 1.26/pipeline.
func combinations(axes []acrossAxis) []acrossCombo {
	combos := []acrossCombo{{vars: map[string]string{}}}

	for _, axis := range axes {
		next := make([]acrossCombo, 0, len(combos)*len(axis.values))

		for _, combo := range combos {
			for _, value := range axis.values {
				expanded := acrossCombo{
					vars: make(map[string]string, len(combo.vars)+1),
					segs: make([]string, 0, len(combo.segs)+1),
				}

				for k, v := range combo.vars {
					expanded.vars[k] = v
				}

				expanded.vars[axis.name] = value
				expanded.segs = append(append(expanded.segs, combo.segs...), value)

				next = append(next, expanded)
			}
		}

		combos = next
	}

	return combos
}

// renderableField is one field a cell's `{{ .vars.<name> }}` substitution
// reaches, paired with the name an error should call it by.
type renderableField struct {
	name  string
	value *string
}

// renderableFields returns the fields where a matrix value can meaningfully
// differ per cell.
//
// The set is deliberately small: the command, the container it runs in, the
// prompt, the working directory, the files the conversation opens holding, and
// the names the step is known by. Rendering everything would mean a template
// failure in an unrelated field could break a pipeline that never asked for
// one.
//
// context_paths: is a LIST, so it contributes one entry per element rather
// than one entry: a renderableField is a single string, and an entry named
// `context_paths[1]` puts an error on the path that has the mistake instead of
// on the whole list. Each entry points INTO the slice, which is why renderCell
// clones it first.
func renderableFields(cell *Step) []renderableField {
	fields := make([]renderableField, 0, 7+len(cell.ContextPaths))
	for i := range cell.Messages {
		fields = append(fields, renderableField{fmt.Sprintf("messages[%d]", i), &cell.Messages[i]})
	}

	fields = append(fields,
		renderableField{"task", &cell.Task},
		renderableField{"run", &cell.Run},
		renderableField{"image", &cell.Image},
		renderableField{"dir", &cell.Dir},
		renderableField{"put", &cell.Put},
		renderableField{"get", &cell.Get},
	)

	for i := range cell.ContextPaths {
		fields = append(fields, renderableField{fmt.Sprintf("context_paths[%d]", i), &cell.ContextPaths[i]})
	}

	return fields
}

// renderCell substitutes `{{ .vars.<name> }}` into the fields where a matrix
// value can meaningfully differ per cell.
func renderCell(label string, cell *Step, combo acrossCombo, parsed templateCache) error {
	// A try: cell keeps every renderable field on the step it wraps rather
	// than on itself, so render through the wrapper. Without this a matrix
	// whose body is a try: rendered NOTHING: each cell ran the literal
	// `{{ .vars.x }}` text and every cell answered to the same unroutable
	// name, since the auto-naming below reads a Task that is always empty on
	// the wrapper.
	//
	// The copy is the load-bearing part. ExpandAcross builds a cell by
	// assigning the step, which copies the struct but SHARES the Try pointer
	// with every other cell — rendering through it in place means cell 1
	// consumes the template and cell 2 finds nothing left to substitute, so
	// all of them end up with cell 1's command under one name.
	if cell.Try != nil {
		inner := *cell.Try

		err := renderCell(label, &inner, combo, parsed)
		if err != nil {
			return err
		}

		cell.Try = &inner

		return nil
	}

	// Captured BEFORE rendering: whether the author distinguished the cells
	// themselves is a question about the template they wrote, not about the
	// text it happened to produce (see nameCell).
	templateName := stepName(*cell)

	// The same aliasing the Try pointer above has, for the same reason:
	// ExpandAcross builds a cell by assigning the step, which copies the struct
	// but SHARES the array behind context_paths and messages with every other
	// cell. renderableFields hands out pointers INTO those arrays, so rendering
	// in place would have cell 1 consume the template and leave cell 2 with
	// cell 1's paths — and, once messages: became a list, cell 1's whole
	// conversation. Every slice this renders through has to be cloned here.
	cell.ContextPaths = slices.Clone(cell.ContextPaths)
	cell.Messages = slices.Clone(cell.Messages)

	for _, field := range renderableFields(cell) {
		rendered, err := renderVars(*field.value, combo, parsed)
		if err != nil {
			return fmt.Errorf("%s: across %s: %w", label, field.name, err)
		}

		*field.value = rendered
	}

	if cell.Put != "" || cell.Task != "" {
		// Rebuilt rather than edited in place: every cell shares the one params map ExpandAcross copied by assignment.
		rendered, err := mapStringLeaves("params", cell.Params, func(name, leaf string) (string, error) {
			out, renderErr := renderVars(leaf, combo, parsed)
			if renderErr != nil {
				return "", fmt.Errorf("%s: across %s: %w", label, name, renderErr)
			}

			return out, nil
		})
		if err != nil {
			return err
		}

		cell.Params, _ = rendered.(map[string]any)
	}

	nameCell(cell, templateName, combo.vars)

	// The cell's coordinates as a capture path, stamped whether or not the
	// matrix collects: it is pure bookkeeping derived from declared axes, and
	// the consumers (executeTask, prepareAgentStep) apply it only to a cell
	// that declares outputs.
	cell.OutputSubdir = strings.Join(combo.segs, "/")

	return nil
}

// nameCell gives a cell an identity distinct from its siblings.
//
// The coordinates land on Label, NOT on the task:/agent:/put: field they used
// to be appended to. Those fields are lookup keys — FindTask, FindAgent, the
// resource — so renaming them renamed the thing being looked up: a matrix over
// a shared tasks: entry failed with `no task named "shared [shard=b]"`, and an
// agent cell could not be renamed at all, leaving every agent cell of a matrix
// answering to one name.
//
// An author who interpolated a variable into the name themselves has already
// made the cells distinct, so nothing is added — their name is the identity,
// and a coordinate suffix on top would be noise.
//
// templateName is the name BEFORE substitution, and asking it rather than the
// rendered name is the whole point. The old check looked for a cell's value as
// a substring of its rendered name, which is a coincidence detector: a matrix
// over `values: [a, b]` on a task named "shared" found the "a" in "shared" and
// concluded the author had distinguished that cell, so one cell was named
// "shared" and its sibling "shared [shard=b]". Whether the author interpolated
// anything is a fact about the template, and the template can simply be asked.
//
// Asked for an AXIS reference, not for braces: count renders identically in
// every shard, so a name interpolating only {{ .vars.count }} is one name N
// times — and identical labels are identical cell hashes, which let shard 2
// cache-skip against shard 1's success on the FIRST build. Only a per-cell
// var makes a name the author's own distinction.
func nameCell(cell *Step, templateName string, vars map[string]string) {
	if len(vars) == 0 || templateName == "" {
		return
	}

	if strings.Contains(templateName, "{{") && templateReferencesAxis(templateName, vars) {
		return
	}

	cell.Label = stepName(*cell) + " [" + coordinates(vars) + "]"
}

// templateReferencesAxis reports whether the template names at least one of
// this matrix's per-cell axis vars. An unparseable template references
// nothing — the fields renderCell renders have already parsed by the time a
// name is decided, so this only happens for a name no substitution touches,
// where the suffix is the safe answer.
func templateReferencesAxis(templateName string, vars map[string]string) bool {
	parsed, err := newAcrossTemplate().Parse(templateName)
	if err != nil || parsed.Tree == nil || parsed.Root == nil {
		return false
	}

	found := false

	walkTemplateFields(parsed.Root, func(node *parse.FieldNode) {
		if len(node.Ident) >= 2 && node.Ident[0] == "vars" {
			if _, ok := vars[node.Ident[1]]; ok {
				found = true
			}
		}
	})

	return found
}

// coordinates renders a cell's variables in declaration-independent, stable
// order for a name suffix.
func coordinates(vars map[string]string) string {
	keys := slices.Sorted(maps.Keys(vars))

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+vars[key])
	}

	return strings.Join(parts, " ")
}

// templateCache holds each distinct field template parsed once per matrix,
// keyed by its source text: every cell renders the same templates.
type templateCache map[string]*template.Template

// mapStringLeaves names each leaf by its path (params.labels[0]) so an error points at the entry with the mistake, and sorts keys so it is the same error every load.
func mapStringLeaves(name string, value any, fn func(name, leaf string) (string, error)) (any, error) {
	switch typed := value.(type) {
	case string:
		return fn(name, typed)
	case map[string]any:
		if typed == nil {
			return typed, nil
		}

		out := make(map[string]any, len(typed))

		for _, key := range slices.Sorted(maps.Keys(typed)) {
			nested, err := mapStringLeaves(name+"."+key, typed[key], fn)
			if err != nil {
				return nil, err
			}

			out[key] = nested
		}

		return out, nil
	case []any:
		out := make([]any, len(typed))

		for i, item := range typed {
			nested, err := mapStringLeaves(fmt.Sprintf("%s[%d]", name, i), item, fn)
			if err != nil {
				return nil, err
			}

			out[i] = nested
		}

		return out, nil
	default:
		return value, nil
	}
}

// renderVars applies `{{ .vars.<name> }}` substitution to one field.
func renderVars(value string, combo acrossCombo, cache templateCache) (string, error) {
	if !strings.Contains(value, "{{") {
		return value, nil
	}

	parsed, ok := cache[value]
	if !ok {
		var err error

		parsed, err = newAcrossTemplate().Option("missingkey=error").Parse(value)
		if err != nil {
			return "", fmt.Errorf("could not parse the template: %w", err)
		}

		cache[value] = parsed
	}

	var out bytes.Buffer

	data := combo.vars
	if combo.count != "" {
		merged := make(map[string]string, len(combo.vars)+1)
		maps.Copy(merged, combo.vars)
		merged["count"] = combo.count
		data = merged
	}

	err := parsed.Execute(&out, map[string]any{"vars": data})
	if err != nil {
		return "", fmt.Errorf("could not render the template: %w", err)
	}

	return out.String(), nil
}
