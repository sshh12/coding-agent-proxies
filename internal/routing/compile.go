// Package routing runs a frozen Starlark module against credential-free snapshots.
package routing

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

//go:embed default.star
var Default string

const (
	MaxSize  = 32 << 10
	maxSteps = 50000
	maxTrace = 100
)

// Policy is immutable. Only an explicit explanation compiles an instrumented
// copy. Ordinary requests reuse the three frozen functions across goroutines.
type Policy struct {
	start, live, offerOnExit *starlark.Function
	lines                    []string
}

// BudgetNames is a credential-free snapshot of the configured names. A
// budget keeps its ID even when it has no keys or no remaining balance.
type BudgetNames []struct{ ID, Name string }

func (names BudgetNames) Lookup(name string) (string, error) {
	name = strings.TrimSpace(name)
	var id string
	for _, b := range names {
		if name != "" && strings.EqualFold(strings.TrimSpace(b.Name), name) {
			if id != "" {
				return "", fmt.Errorf("ambiguous budget name %q. See apx limit", name)
			}
			id = b.ID
		}
	}
	if id == "" {
		return "", fmt.Errorf("unknown budget name %q. See apx limit", name)
	}
	return id, nil
}

func (names BudgetNames) budgetID(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackArgs("budget_id", args, kwargs, "name", &name); err != nil {
		return nil, err
	}
	id, err := names.Lookup(name)
	if err != nil {
		return nil, err
	}
	return starlark.String(id), nil
}

func Parse(source string, names BudgetNames) (*Policy, error)   { return compile(source, names, false) }
func Explain(source string, names BudgetNames) (*Policy, error) { return compile(source, names, true) }

func newThread() *starlark.Thread {
	t := &starlark.Thread{Name: "routing", Print: func(*starlark.Thread, string) {}}
	t.SetMaxExecutionSteps(maxSteps)
	return t
}

func compile(source string, names BudgetNames, explain bool) (*Policy, error) {
	if len(source) > MaxSize || !utf8.ValidString(source) {
		return nil, fmt.Errorf("routing.star must be UTF-8 and at most %d bytes", MaxSize)
	}
	opts := &syntax.FileOptions{}
	file, err := opts.Parse("routing.star", source, 0)
	if err != nil {
		return nil, err
	}
	p := &Policy{}
	env := starlark.StringDict{
		"budget_id": starlark.NewBuiltin("budget_id", slices.Clone(names).budgetID),
	}
	if explain {
		p.lines = strings.Split(source, "\n")
		instrument(file, env)
	}
	prog, err := starlark.FileProgram(file, env.Has)
	if err != nil {
		return nil, err
	}
	if prog.NumLoads() != 0 {
		return nil, fmt.Errorf("routing.star cannot load other modules")
	}
	globals, err := prog.Init(newThread(), env)
	if err != nil {
		return nil, evalError(err)
	}
	globals.Freeze()
	for _, entry := range []struct {
		name string
		dest **starlark.Function
	}{
		{"start", &p.start}, {"live", &p.live}, {"offer_on_exit", &p.offerOnExit},
	} {
		fn, ok := globals[entry.name].(*starlark.Function)
		if !ok || fn.NumParams() != 1 || fn.NumKwonlyParams() != 0 || fn.HasVarargs() || fn.HasKwargs() {
			return nil, fmt.Errorf("routing.star must define %s(ctx) with one positional parameter", entry.name)
		}
		*entry.dest = fn
	}
	return p, nil
}

func evalError(err error) error {
	if e, ok := err.(*starlark.EvalError); ok {
		return fmt.Errorf("%s", e.Backtrace())
	}
	return err
}

// Add identity calls around conditions and return values. This preserves
// short circuiting and evaluates each expression just once, even in helpers.
func instrument(file *syntax.File, env starlark.StringDict) {
	wrap := func(pos syntax.Position, x syntax.Expr, name string) syntax.Expr {
		return &syntax.CallExpr{Fn: &syntax.Ident{NamePos: pos, Name: name}, Lparen: pos, Args: []syntax.Expr{x}, Rparen: pos}
	}
	const test, ret = "__apx_branch", "__apx_return"
	syntax.Walk(file, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.IfStmt:
			n.Cond = wrap(n.If, n.Cond, test)
		case *syntax.IfClause:
			n.Cond = wrap(n.If, n.Cond, test)
		case *syntax.CondExpr:
			n.Cond = wrap(n.If, n.Cond, test)
		case *syntax.ReturnStmt:
			if n.Result != nil {
				n.Result = wrap(n.Return, n.Result, ret)
			}
		}
		return true
	})
	for _, name := range []string{test, ret} {
		env[name] = starlark.NewBuiltin(name, func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
			if len(args) != 1 || len(kw) != 0 {
				return nil, fmt.Errorf("invalid trace call")
			}
			if ev, ok := t.Local("evaluation").(*evaluation); ok {
				frame := t.CallFrame(1)
				line := int(frame.Pos.Line)
				if line > 0 && line <= len(ev.policy.lines) {
					result := "return"
					if name == test {
						result = args[0].Truth().String()
					}
					ev.trace("%s:%d  %s  [%s]", frame.Name, line, strings.TrimSpace(ev.policy.lines[line-1]), result)
				}
			}
			return args[0], nil
		})
	}
}
