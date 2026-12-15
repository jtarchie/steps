package config

// A task's params: — values handed to its commands as environment variables, Concourse's task params.

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

//nolint:gochecknoglobals // compiled once, read-only
var paramNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// builtinRefusedParams are a built-in task's names it cannot honour, refused by name: "declares no such param" would read as a typo for a param that means something on its sibling.
//
//nolint:gochecknoglobals // read-only table
var builtinRefusedParams = map[string]map[string]string{
	"@builtin/kaniko-build": {"IMAGE_PLATFORM": "kaniko builds only for the platform of the machine it runs on; @builtin/oci-build builds for others"},
}

// refusedParam is the first of params that task cannot honour, and why.
func refusedParam(task string, params map[string]any) (string, string) {
	for _, name := range slices.Sorted(maps.Keys(params)) {
		if why, refused := builtinRefusedParams[task][name]; refused {
			return name, why
		}
	}

	return "", ""
}

// mergeParams is base with each of over's names replacing base's; nil when both are.
func mergeParams(base, over map[string]any) map[string]any {
	if base == nil && over == nil {
		return nil
	}

	merged := make(map[string]any, len(base)+len(over))
	maps.Copy(merged, base)
	maps.Copy(merged, over)

	return merged
}

// paramEnv is params as the environment a command sees: a string as written, null unset, anything else as JSON, as Concourse passes them.
func paramEnv(params map[string]any) map[string]string {
	if len(params) == 0 {
		return nil
	}

	env := make(map[string]string, len(params))

	for name, value := range params {
		switch v := value.(type) {
		case nil:
			continue
		case string:
			env[name] = v
		default:
			encoded, err := json.Marshal(v)
			if err != nil {
				// A YAML-decoded value always encodes; %v is only the fallback a hand-built config could reach.
				env[name] = fmt.Sprint(v)

				continue
			}

			env[name] = string(encoded)
		}
	}

	return env
}

// validateTaskParams checks every tasks: entry's declared names, then every task step's: a step may set only what its entry declares, and no name may also come from env:, secrets: or steps itself.
func (c *Config) validateTaskParams() error {
	for i := range c.Tasks {
		task := &c.Tasks[i]

		if name, why := refusedParam(task.Name, task.Params); name != "" {
			return fmt.Errorf("task %q: params.%s: %s", task.Name, name, why)
		}

		err := checkParamNames(fmt.Sprintf("task %q", task.Name), task.Params, task.Env, task.Secrets)
		if err != nil {
			return err
		}
	}

	for _, job := range c.Jobs {
		err := job.visitSteps(c.checkStepParams)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) checkStepParams(label string, step *Step) error {
	if step.Task == "" {
		return nil
	}

	if name, why := refusedParam(step.Task, step.Params); name != "" {
		return fmt.Errorf("%s: params.%s: %s", label, name, why)
	}

	err := c.checkBuiltinBuild(label, step)
	if err != nil || step.Params == nil {
		return err
	}

	entry := c.taskEntry(*step)
	if entry != nil {
		for _, name := range slices.Sorted(maps.Keys(step.Params)) {
			if _, declared := entry.Params[name]; !declared {
				return fmt.Errorf("%s: params.%s: task %q declares no such param (it declares %s)", label, name, entry.Name, declaredParams(entry.Params))
			}
		}
	}

	rt, err := c.ResolveTask(*step)
	if err != nil {
		return nil //nolint:nilerr // an unresolvable task is validateStepReferences' to report
	}

	return checkParamNames(label, step.Params, rt.Env, rt.Secrets)
}

// builtinBuilderCaches is each built-in builder's cache directory, as its run: names it, which a CONTEXT must stay out of.
//
//nolint:gochecknoglobals // read-only table
var builtinBuilderCaches = map[string]string{"@builtin/oci-build": "buildkit", "@builtin/kaniko-build": "kaniko"}

// checkBuiltinBuild refuses a CONTEXT holding the step's cache and image/ output, which a COPY would bake in, and for kaniko, whose RUN runs in the step's own container, the step's environment.
func (c *Config) checkBuiltinBuild(label string, step *Step) error {
	cache, builder := builtinBuilderCaches[step.Task]
	if !builder || step.Run != "" {
		return nil
	}

	rt, err := c.ResolveTask(*step)
	if err != nil {
		return nil //nolint:nilerr // an unresolvable task is validateStepReferences' to report
	}

	// A tasks: entry replacing run: is a build of the pipeline's own; what follows is the shipped script's contract.
	if shipped := builtinTaskRun(step.Task); shipped != "" && rt.Run != shipped {
		return nil
	}

	if step.Task == "@builtin/kaniko-build" {
		err = kanikoEnvProblem(label, &rt)
		if err != nil {
			return err
		}
	}

	problem := builderContextProblem(rt.Params["CONTEXT"], cache)
	if problem != "" {
		return fmt.Errorf("%s: params.CONTEXT: %s; point CONTEXT at the source directory, an input such as src/app", label, problem)
	}

	return nil
}

// kanikoEnvProblem refuses the step's environment, which kaniko's RUN, running in the step's own container, can read.
func kanikoEnvProblem(label string, rt *ResolvedTask) error {
	const leak = "a Dockerfile's RUN can read the step's environment, which BuildKit's sandbox keeps from it; a build that needs a credential needs @builtin/oci-build"

	switch {
	case len(rt.Env) > 0:
		return fmt.Errorf("%s: env: %s", label, leak)
	case len(rt.Secrets) > 0:
		return fmt.Errorf("%s: secrets: %s", label, leak)
	}

	return nil
}

// builtinTaskRun is the run: the built-in task name ships with, or "" when there is none.
func builtinTaskRun(name string) string {
	short, _ := strings.CutPrefix(name, "@builtin/")

	data, err := builtinFS.ReadFile("tasks/" + short + ".yml")
	if err != nil {
		return ""
	}

	var task Task

	err = strictUnmarshal(data, &task)
	if err != nil {
		return ""
	}

	return task.Run
}

// builderContextProblem is why context cannot be the build context of a builder caching in cache, or "".
func builderContextProblem(context, cache string) string {
	if context == "" {
		return "required"
	}

	// Both scripts hand the builder $PWD/$CONTEXT, so a leading / is still the step root.
	top, _, _ := strings.Cut(path.Clean(strings.TrimLeft(context, "/")), "/")
	if top == "." || top == ".." || top == cache || top == "image" {
		return fmt.Sprintf("%q holds the step's build cache or its image/ output, which a COPY would build into the image, a new digest every build", context)
	}

	return ""
}

func checkParamNames(label string, params map[string]any, env []string, secrets map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(params)) {
		switch {
		case !paramNamePattern.MatchString(name):
			return fmt.Errorf("%s: params.%s: not a variable name ([A-Za-z_][A-Za-z0-9_]*)", label, name)
		case slices.Contains(reservedEnvNames, name) || strings.HasPrefix(name, "STEPS_PENDING_"):
			return fmt.Errorf("%s: params.%s: set by steps for every step (build metadata)", label, name)
		case slices.Contains(env, name):
			return fmt.Errorf("%s: params.%s: also named in env:; one name, one source", label, name)
		}

		if _, isSecret := secrets[name]; isSecret {
			return fmt.Errorf("%s: params.%s: also named in secrets:; one name, one source", label, name)
		}
	}

	return nil
}

func declaredParams(params map[string]any) string {
	if len(params) == 0 {
		return "none"
	}

	return strings.Join(slices.Sorted(maps.Keys(params)), ", ")
}
