package internal

import (
	"fmt"
	"go/types"
	"runtime"
	"strings"

	"symbolic-execution-course/internal/memory"
	"symbolic-execution-course/internal/symbolic"
)

type objectKey struct {
	typ  string
	addr int64
}

type testValues struct {
	gen    *testGenerator
	heap   *memory.SymbolicMemory
	eval   func(expr) expr
	names  map[objectKey]string
	prefix string
	setup  strings.Builder
}

func (gen *testGenerator) materialize(state Interpreter) *testValues {
	frame := state.CallStack[0]
	var terms []expr
	cond := state.PathCondition
	var preferred []expr
	for _, view := range state.views {
		preferred = append(preferred, binary(view.length, symbolic.NewIntConstant(8), symbolic.LE))
	}
	for _, p := range frame.Function.Params {
		value := frame.LocalMemory[p.Name()]
		switch t := p.Type().Underlying().(type) {
		case *types.Basic:
			terms = append(terms, value)
			if t.Info()&types.IsInteger != 0 {
				bits := 8 * types.SizesFor("gc", runtime.GOARCH).Sizeof(t)
				if t.Info()&types.IsUnsigned != 0 {
					cond = and(cond, binary(value, zero, symbolic.GE))
					bits++
				}
				if bits < 64 {
					limit := int64(1) << (bits - 1)
					cond = and(cond, binary(value, symbolic.NewIntConstant(-limit), symbolic.GE), binary(value, symbolic.NewIntConstant(limit-1), symbolic.LE))
				}
			}
		case *types.Pointer:
			if st, ok := t.Elem().Underlying().(*types.Struct); ok {
				for j := range st.NumFields() {
					if b, ok := st.Field(j).Type().Underlying().(*types.Basic); ok && b.Info()&types.IsFloat != 0 {
						field := state.Analyser.inputHeap.GetFieldValue(value.(*symbolic.Ref), j)
						preferred = append(preferred, binary(field, symbolic.NewFloatConstant(-1), symbolic.GE), binary(field, symbolic.NewFloatConstant(1), symbolic.LE))
					}
				}
			}
			terms = append(terms, value)
		case *types.Slice:
			terms = append(terms, value)
		}
	}
	if r := frame.ReturnValue; r != nil && state.Panic == nil {
		switch r.(type) {
		case *memory.StructValue, *memory.ArrayValue:
		default:
			terms = append(terms, r)
		}
	}
	preferredCond := cond
	if len(preferred) > 0 {
		preferredCond = and(append(preferred, cond)...)
	}
	session, model := state.Analyser.modelFor(preferredCond, terms)
	if model == nil && preferredCond != cond {
		session, model = state.Analyser.modelFor(cond, terms)
	}
	if model == nil {
		panic("no concrete inputs for " + frame.Function.Name())
	}
	return &testValues{gen: gen, heap: state.Analyser.inputHeap, names: make(map[objectKey]string), prefix: "arg", eval: func(x expr) expr {
		v, err := session.translator.Evaluate(model, x)
		if err != nil {
			panic(err)
		}
		return v
	}}
}

func (m *testValues) value(t types.Type, x expr) string {
	typ := localType(t)
	switch u := t.Underlying().(type) {
	case *types.Struct:
		fields := make([]string, u.NumFields())
		for j := range fields {
			field := u.Field(j)
			fields[j] = field.Name() + ": " + m.value(field.Type(), x.(*memory.StructValue).Field(j))
		}
		return typ + "{" + strings.Join(fields, ", ") + "}"
	case *types.Array:
		var items []string
		for j := range u.Len() {
			items = append(items, m.value(u.Elem(), x.(*memory.ArrayValue).Element(symbolic.NewIntConstant(j))))
		}
		return typ + "{" + strings.Join(items, ", ") + "}"
	case *types.Pointer, *types.Slice:
		ref := m.eval(x).(*symbolic.Ref)
		addr := ref.Addr.(*symbolic.IntConstant).Value
		if addr == 0 {
			return "(" + typ + ")(nil)"
		}
		key := objectKey{typ, addr}
		if name, ok := m.names[key]; ok {
			return name
		}
		name := fmt.Sprintf("%s%d", m.prefix, len(m.names))
		m.names[key] = name
		root := memory.Root(ref)
		if p, ok := u.(*types.Pointer); ok {
			fmt.Fprintf(&m.setup, "%s := new(%s)\n", name, localType(p.Elem()))
			value := m.value(p.Elem(), m.heap.Read(root))
			fmt.Fprintf(&m.setup, "*%s = %s\n", name, value)
		} else {
			length := m.eval(m.heap.Read(root.Field(0))).(*symbolic.IntConstant).Value
			if length < 0 || length > 10000 {
				panic(fmt.Sprintf("invalid test slice length %d", length))
			}
			fmt.Fprintf(&m.setup, "%s := make(%s,%d)\n", name, typ, length)
			for j := range length {
				elem := m.heap.Read(root.Field(1).Element(symbolic.NewIntConstant(j)))
				item := m.value(u.(*types.Slice).Elem(), elem)
				fmt.Fprintf(&m.setup, "%s[%d] = %s\n", name, j, item)
			}
		}
		return name
	default:
		return m.gen.literal(m.eval(x))
	}
}
