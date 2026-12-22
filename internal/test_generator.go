package internal

import (
	"bytes"
	"fmt"
	"go/format"
	"go/types"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	builder "symbolic-execution-course/internal/ssa"
	"symbolic-execution-course/internal/symbolic"

	"golang.org/x/tools/go/ssa"
)

type testGenerator struct {
	body    bytes.Buffer
	imports map[string]bool
}

type testCase struct {
	state  Interpreter
	blocks map[*ssa.BasicBlock]int
	length int
}

func (c testCase) preferTo(other testCase) bool {
	if (c.state.Panic == nil) != (other.state.Panic == nil) {
		return c.state.Panic == nil
	}
	return c.length < other.length
}

func minimize(cases []testCase) []testCase {
	covered := make(map[*ssa.BasicBlock]bool)
	var selected []testCase
	for {
		best, bestGain := -1, 0
		for i, c := range cases {
			gain := 0
			for block := range c.blocks {
				if !covered[block] {
					gain++
				}
			}
			if gain > bestGain || gain > 0 && gain == bestGain && c.preferTo(cases[best]) {
				best, bestGain = i, gain
			}
		}
		if best < 0 {
			break
		}
		for block := range cases[best].blocks {
			covered[block] = true
		}
		selected = append(selected, cases[best])
	}
	return selected
}

func collectCases(fn *ssa.Function) []testCase {
	var cases []testCase
	for _, state := range analyseFunction(fn) {
		blocks := state.CallStack[0].BlockVisits
		length := 0
		for _, visits := range blocks {
			length += visits
		}
		cases = append(cases, testCase{
			state:  state,
			blocks: blocks,
			length: length,
		})
	}
	return minimize(cases)
}

func localType(t types.Type) string {
	return types.TypeString(t, func(*types.Package) string { return "" })
}

func (gen *testGenerator) function(fn *ssa.Function) {
	name, call := fn.Name(), fn.Name()
	if recv := fn.Signature.Recv(); recv != nil {
		typ := localType(recv.Type())
		name = strings.TrimPrefix(typ, "*") + "_" + name
		call = "(" + typ + ")." + call
	}
	fmt.Fprintf(&gen.body, "func Test_%s(t *testing.T) {\n", name)
	for _, c := range collectCases(fn) {
		gen.testCase(call, c)
	}
	gen.body.WriteString("}\n\n")
}

func (gen *testGenerator) testCase(function string, c testCase) {
	frame := c.state.CallStack[0]
	m := gen.materialize(c.state)
	args := make([]string, len(frame.Function.Params))
	labels := make([]string, len(frame.Function.Params))
	for j, p := range frame.Function.Params {
		args[j] = m.value(p.Type(), frame.LocalMemory[p.Name()])
		labels[j] = p.Name() + "=" + args[j]
	}
	call := fmt.Sprintf("%s(%s)", function, strings.Join(args, ", "))

	fmt.Fprintf(&gen.body, "t.Run(%q, func(t *testing.T) {\n", strings.Join(labels, ","))
	gen.body.WriteString(m.setup.String())
	switch {
	case c.state.Panic != nil:
		gen.expectPanic(c.state.Panic.Message)
		fmt.Fprintf(&gen.body, "%s\n", call)
	case frame.ReturnValue == nil:
		fmt.Fprintf(&gen.body, "%s\n", call)
	default:
		resultType := frame.Function.Signature.Results().At(0).Type()
		if _, scalar := resultType.Underlying().(*types.Basic); scalar {
			gen.expectResult(call, m.eval(frame.ReturnValue))
		} else {
			m.heap = c.state.Heap
			m.setup.Reset()
			m.names = make(map[objectKey]string)
			m.prefix = "want"
			want := m.value(resultType, frame.ReturnValue)
			gen.body.WriteString(m.setup.String())
			gen.imports["reflect"] = true
			fmt.Fprintf(&gen.body, "if got := %s; !reflect.DeepEqual(got, %s) { t.Errorf(\"got %%v, want %%v\", got, %s) }\n", call, want, want)
		}
	}
	gen.body.WriteString("})\n")
}

func (gen *testGenerator) expectPanic(message string) {
	gen.body.WriteString("defer func() {\nr := recover()\n")
	gen.body.WriteString("if r == nil {\nt.Fatal(\"expected panic\")\n}\n")
	if message != "" {
		gen.imports["fmt"] = true
		gen.imports["strings"] = true
		fmt.Fprintf(&gen.body, "if !strings.Contains(fmt.Sprint(r), %q) {\n", message)
		fmt.Fprintf(&gen.body, "t.Fatalf(\"expected panic %%q, got %%v\", %q, r)\n}\n", message)
	}
	gen.body.WriteString("}()\n")
}

func (gen *testGenerator) expectResult(call string, result symbolic.SymbolicExpression) {
	if f, ok := result.(*symbolic.FloatConstant); ok && math.IsNaN(f.Value) {
		fmt.Fprintf(&gen.body, "if got := %s; got == got {\n", call)
		gen.body.WriteString("t.Errorf(\"got %v, want NaN\", got)\n}\n")
		return
	}
	want := gen.literal(result)
	fmt.Fprintf(&gen.body, "if got := %s; got != %s {\n", call, want)
	fmt.Fprintf(&gen.body, "t.Errorf(\"got %%v, want %%v\", got, %s)\n}\n", want)
}

func (gen *testGenerator) literal(value symbolic.SymbolicExpression) string {
	switch value := value.(type) {
	case *symbolic.StringConstant:
		return strconv.Quote(value.Value)
	case *symbolic.IntConstant:
		return strconv.FormatInt(value.Value, 10)
	case *symbolic.BoolConstant:
		return strconv.FormatBool(value.Value)
	case *symbolic.FloatConstant:
		switch v := value.Value; {
		case math.IsNaN(v):
			gen.imports["math"] = true
			return "math.NaN()"
		case math.IsInf(v, 0):
			gen.imports["math"] = true
			return fmt.Sprintf("math.Inf(%d)", int(math.Copysign(1, v)))
		case v == 0 && math.Signbit(v):
			gen.imports["math"] = true
			return "math.Copysign(0, -1)"
		default:
			return strconv.FormatFloat(v, 'g', -1, 64)
		}
	}
	panic(fmt.Sprintf("unsupported test value %s of type %s", value, value.Type()))
}

func (gen *testGenerator) file(pkg string) []byte {
	var out bytes.Buffer
	out.WriteString("// Code generated by symbolic-execution-course test generator. DO NOT EDIT.\n\n")
	fmt.Fprintf(&out, "package %s\n\nimport (\n", pkg)
	for _, path := range slices.Sorted(maps.Keys(gen.imports)) {
		fmt.Fprintf(&out, "%q\n", path)
	}
	out.WriteString(")\n\n")
	out.Write(gen.body.Bytes())
	return out.Bytes()
}

func GenerateTestFile(sourceFile string) string {
	pkg, functions, err := builder.NewBuilder().BuildFile(sourceFile)
	if err != nil {
		panic(err)
	}
	gen := &testGenerator{imports: map[string]bool{"testing": true}}
	for _, fn := range functions {
		gen.function(fn)
	}
	formatted, err := format.Source(gen.file(pkg))
	if err != nil {
		panic(err)
	}
	testFile := strings.TrimSuffix(sourceFile, ".go") + "_test.go"
	if err := os.WriteFile(testFile, formatted, 0o644); err != nil {
		panic(err)
	}
	return testFile
}
