package bridge

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A task may name the model and the effort (thinking level) its worker's
// session is started with. They are checked here because Claude Code only
// warns about an unknown effort and carries on without it, and starts a
// session on an unknown model whose every turn then fails.

// runtimeDefault, as a model or effort, clears the task's own.
const runtimeDefault = "default"

var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// modelRE is an alias, or a full model id. Whether a well-formed id exists
// is not known here: new models must not need a new release.
var modelRE = regexp.MustCompile(`^(fable|opus|sonnet|haiku|claude-(fable|opus|sonnet|haiku)-[0-9]+(-[0-9]+)*)(\[1m\])?$`)

// checkRuntime refuses a model or effort no session can be started with.
// Empty (not given) and "default" pass.
func checkRuntime(model, effort string) error {
	if effort != "" && effort != runtimeDefault && !slices.Contains(efforts, effort) {
		return fmt.Errorf("effort %q is not one of %s (or default, for what every worker runs with)", effort, strings.Join(efforts, ", "))
	}
	if model != "" && model != runtimeDefault && !modelRE.MatchString(model) {
		return fmt.Errorf("model %q is not one of fable, opus, sonnet, haiku or a full model id such as claude-opus-5-6 (or default, for what every worker runs with)", model)
	}
	return nil
}

// setRuntime sets what is given: empty leaves a value, "default" clears it.
func (t *Task) setRuntime(model, effort string) {
	set := func(field *string, v string) {
		switch v {
		case "":
		case runtimeDefault:
			*field = ""
		default:
			*field = v
		}
	}
	set(&t.Model, model)
	set(&t.Effort, effort)
}
