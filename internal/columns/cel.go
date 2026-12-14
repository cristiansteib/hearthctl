package columns

import (
	"fmt"
	"reflect"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/ext"
	"google.golang.org/protobuf/types/known/structpb"
)

// costLimit bounds one evaluation, so a user's expression cannot hang a
// table render.
const costLimit = 100_000

var (
	envOnce            sync.Once
	exprEnv, healthEnv *cel.Env
	envErr             error
	programs           sync.Map // key → cel.Program
	structValueType    = reflect.TypeOf(&structpb.Value{})
)

func numberFunc(name string, f func(float64) string) cel.EnvOption {
	bind := func(conv func(ref.Val) float64) cel.OverloadOpt {
		return cel.UnaryBinding(func(v ref.Val) ref.Val { return types.String(f(conv(v))) })
	}
	return cel.Function(name,
		cel.Overload(name+"_int", []*cel.Type{cel.IntType}, cel.StringType,
			bind(func(v ref.Val) float64 { return float64(v.(types.Int)) })),
		cel.Overload(name+"_uint", []*cel.Type{cel.UintType}, cel.StringType,
			bind(func(v ref.Val) float64 { return float64(v.(types.Uint)) })),
		cel.Overload(name+"_double", []*cel.Type{cel.DoubleType}, cel.StringType,
			bind(func(v ref.Val) float64 { return float64(v.(types.Double)) })),
	)
}

func envs() (*cel.Env, *cel.Env, error) {
	envOnce.Do(func() {
		base := []cel.EnvOption{
			cel.Variable("self", cel.DynType),
			ext.Strings(),
			cel.OptionalTypes(),
			numberFunc("quantity", Quantity),
			numberFunc("percent", Percent),
			cel.Function("age",
				cel.Overload("age_string", []*cel.Type{cel.StringType}, cel.StringType,
					cel.UnaryBinding(func(v ref.Val) ref.Val { return types.String(Age(string(v.(types.String)))) })),
				cel.Overload("age_timestamp", []*cel.Type{cel.TimestampType}, cel.StringType,
					cel.UnaryBinding(func(v ref.Val) ref.Val { return types.String(Age(v.Value().(time.Time))) })),
			),
		}
		if exprEnv, envErr = cel.NewEnv(base...); envErr != nil {
			return
		}
		healthEnv, envErr = exprEnv.Extend(cel.Variable("value", cel.StringType))
	})
	return exprEnv, healthEnv, envErr
}

// program compiles src (cached). health selects the environment with
// `value`, and requires a string result.
func program(src string, health bool) (cel.Program, error) {
	key := fmt.Sprint(health, "\x00", src)
	if p, ok := programs.Load(key); ok {
		return p.(cel.Program), nil
	}
	e, h, err := envs()
	if err != nil {
		return nil, err
	}
	env := e
	if health {
		env = h
	}
	ast, iss := env.Compile(src)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if health && !ast.OutputType().IsAssignableType(cel.StringType) {
		return nil, fmt.Errorf("must return a string (\"ok\", \"info\", \"warn\", \"bad\" or \"\"), not %s", ast.OutputType())
	}
	p, err := env.Program(ast, cel.CostLimit(costLimit))
	if err != nil {
		return nil, err
	}
	programs.Store(key, p)
	return p, nil
}

// evalExpr evaluates src with self = obj (and value, for a health
// expression). A missing field or any other error gives false.
func evalExpr(src string, obj any, health bool, value string) (any, bool) {
	p, err := program(src, health)
	if err != nil {
		return nil, false
	}
	vars := map[string]any{"self": obj}
	if health {
		vars["value"] = value
	}
	out, _, err := p.Eval(vars)
	if err != nil || types.IsError(out) || types.IsUnknown(out) {
		return nil, false
	}
	return native(out)
}

// native converts a CEL value to the plain Go values the formatter knows.
func native(v ref.Val) (any, bool) {
	switch t := v.(type) {
	case types.String:
		return string(t), true
	case types.Int:
		return int64(t), true
	case types.Uint:
		return uint64(t), true
	case types.Double:
		return float64(t), true
	case types.Bool:
		return bool(t), true
	case types.Null:
		return nil, false
	case types.Timestamp:
		return t.Time, true
	case types.Duration:
		return t.Duration, true
	}
	pb, err := v.ConvertToNative(structValueType)
	if err != nil {
		return nil, false
	}
	return numbers(pb.(*structpb.Value).AsInterface()), true
}
