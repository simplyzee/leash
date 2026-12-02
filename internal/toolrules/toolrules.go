/*
Copyright 2026 simplyzee.
*/

// Package toolrules compiles and evaluates AgentPolicy tool rules: CEL
// conditions on an MCP tool call's arguments.
package toolrules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

const (
	// MaxArguments is the largest arguments object a rule is evaluated on.
	// Bigger calls to a tool that has rules are denied.
	MaxArguments = 64 << 10
	// costLimit bounds one evaluation, as Kubernetes does for CEL.
	costLimit = 1_000_000
)

var env = func() *cel.Env {
	e, err := cel.NewEnv(
		cel.Variable("args", cel.MapType(cel.StringType, cel.DynType)),
		cel.CrossTypeNumericComparisons(true),
		ext.Strings(),
		ext.Lists(),
		ext.Sets(),
	)
	if err != nil {
		panic(fmt.Sprintf("tool rules: CEL environment: %v", err))
	}
	return e
}()

// Rule is a compiled tool rule.
type Rule struct {
	leashv1alpha1.ToolRule
	prg cel.Program
}

// Compile compiles one server's rules. The error names every rule that failed.
func Compile(rules []leashv1alpha1.ToolRule) ([]Rule, error) {
	out := make([]Rule, 0, len(rules))
	var errs []error
	for _, r := range rules {
		prg, err := compile(r.When)
		if err != nil {
			errs = append(errs, fmt.Errorf("rule %q: %w", r.Name, err))
			continue
		}
		out = append(out, Rule{ToolRule: r, prg: prg})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func compile(expr string) (cel.Program, error) {
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("when must return a bool, not %s", t)
	}
	return env.Program(ast, cel.CostLimit(costLimit), cel.InterruptCheckFrequency(100))
}

// Applies reports whether the rule covers this tool.
func (r Rule) Applies(tool string) bool {
	for _, p := range r.Tools {
		if ok, _ := path.Match(p, tool); ok {
			return true
		}
	}
	return false
}

// Match returns the first rule that applies to the tool and whose condition is
// true for args. A nil rule and nil error mean no rule matched. An error means
// the call must be denied: the arguments couldn't be read, or a rule failed to
// evaluate (the returned rule is the one that failed).
func Match(rules []Rule, tool string, args json.RawMessage) (*Rule, error) {
	var applicable []int
	for i := range rules {
		if rules[i].Applies(tool) {
			applicable = append(applicable, i)
		}
	}
	if len(applicable) == 0 {
		return nil, nil
	}
	parsed, err := parseArgs(args)
	if err != nil {
		return nil, err
	}
	vars := map[string]any{"args": parsed}
	for _, i := range applicable {
		r := &rules[i]
		out, _, err := r.prg.Eval(vars)
		if err != nil {
			return r, fmt.Errorf("rule %q: %w", r.Name, err)
		}
		b, ok := out.Value().(bool)
		if !ok {
			return r, fmt.Errorf("rule %q: when returned %s, not a bool", r.Name, out.Type().TypeName())
		}
		if b {
			return r, nil
		}
	}
	return nil, nil
}

func parseArgs(raw json.RawMessage) (map[string]any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return map[string]any{}, nil
	}
	if len(raw) > MaxArguments {
		return nil, fmt.Errorf("arguments are larger than %d KiB, too large to check against the tool rules", MaxArguments>>10)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object to check against the tool rules: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}
