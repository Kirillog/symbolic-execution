package internal

import (
	"container/heap"
	"go/types"
	"symbolic-execution-course/internal/memory"
	"symbolic-execution-course/internal/ssa"
	"symbolic-execution-course/internal/symbolic"
	"symbolic-execution-course/internal/translator"

	"github.com/ebukreev/go-z3/z3"
	xssa "golang.org/x/tools/go/ssa"
)

type Analyser struct {
	inputHeap    *memory.SymbolicMemory
	structs      map[*types.Struct]*symbolic.StructT
	slices       map[symbolic.ExpressionType]*symbolic.StructT
	Function     *xssa.Function
	StatesQueue  PriorityQueue
	PathSelector PathSelector
	Results      []Interpreter
	satisfiable  map[symbolic.SymbolicExpression]bool
	sessions     map[sessionOpt]*solverSession
}

type sessionOpt struct {
	bitvectors bool
	floats     bool
}

const maxSteps = 10000
const maxBlockVisits = 50

func Analyse(source string, functionName string) []Interpreter {
	builder := ssa.NewBuilder()

	function, err := builder.ParseAndBuildSSA(source, functionName)
	if err != nil {
		panic(err)
	}

	return analyseFunction(function, false)
}

func analyseFunction(function *xssa.Function, forTests bool) []Interpreter {
	analyser := &Analyser{
		Function:     function,
		PathSelector: &RandomPathSelector{},
		satisfiable:  make(map[symbolic.SymbolicExpression]bool),
		sessions:     make(map[sessionOpt]*solverSession),
	}
	var missing map[edge]bool
	visitLimit := maxBlockVisits
	if forTests {
		analyser.PathSelector = &coverageSelector{}
		missing = make(map[edge]bool)
		for _, block := range function.Blocks {
			for _, succ := range block.Succs {
				missing[edge{block, succ}] = true
			}
		}
		visitLimit = 2 * maxBlockVisits
	}
	for _, state := range analyser.initialStates() {
		if forTests {
			state.CallStack[0].edges = map[edge]bool{{nil, function.Blocks[0]}: true}
		}
		analyser.push(state)
	}

	for step := 0; step < maxSteps && analyser.StatesQueue.Len() > 0; step++ {
		state := heap.Pop(&analyser.StatesQueue).(*Item).value
		frame := state.CallStack[len(state.CallStack)-1]
		if frame.BlockVisits[frame.Block] > visitLimit || !analyser.isSatisfiable(state.PathCondition) {
			continue
		}

		if frame.Block == nil {
			analyser.Results = append(analyser.Results, state)
			if forTests && state.Panic == nil {
				for e := range frame.edges {
					delete(missing, e)
				}
				if len(missing) == 0 {
					break
				}
			}
			continue
		}

		for _, next := range state.interpretDynamically(frame.Block.Instrs[frame.InstrIdx]) {
			analyser.push(next)
		}
	}
	return analyser.Results
}

func (analyser *Analyser) push(state Interpreter) {
	heap.Push(&analyser.StatesQueue, &Item{
		value:    state,
		priority: analyser.PathSelector.CalculatePriority(state),
	})
}

func (a *Analyser) initialStates() []Interpreter {
	a.structs = make(map[*types.Struct]*symbolic.StructT)
	a.slices = make(map[symbolic.ExpressionType]*symbolic.StructT)
	mem := memory.NewSymbolicMemory()
	a.inputHeap = mem.Clone()
	states := []Interpreter{{
		CallStack:     []CallStackFrame{newFrame(a.Function)},
		Heap:          &mem,
		Analyser:      a,
		PathCondition: symbolic.NewBoolConstant(true),
		locations:     make(map[*symbolic.Ref]memory.Address),
		views:         make(map[*symbolic.Ref]sliceView),
	}}
	for _, p := range a.Function.Params {
		iface, isInterface := p.Type().Underlying().(*types.Interface)
		if !isInterface {
			for j := range states {
				state := &states[j]
				state.CallStack[0].LocalMemory[p.Name()] = state.input(p.Name(), p.Type())
			}
			continue
		}
		var next []Interpreter
		for _, state := range states {
			for _, t := range a.implementations(iface) {
				branch := state.Clone()
				branch.CallStack[0].LocalMemory[p.Name()] = &boxed{SymbolicExpression: branch.input(p.Name(), t), dynamic: t}
				next = append(next, branch)
			}
			state.CallStack[0].LocalMemory[p.Name()] = memory.Zero(a.symbolicType(p.Type()))
			next = append(next, state)
		}
		states = next
	}
	return states
}

func (a *Analyser) implementations(iface *types.Interface) []types.Type {
	if iface.NumMethods() == 0 {
		return nil
	}
	var result []types.Type
	for _, member := range a.Function.Pkg.Members {
		named, ok := member.(*xssa.Type)
		if !ok || types.IsInterface(named.Type()) {
			continue
		}
		t := named.Type()
		if !types.Implements(t, iface) {
			t = types.NewPointer(t)
		}
		if types.Implements(t, iface) {
			result = append(result, t)
		}
	}
	return result
}

func (i *Interpreter) input(name string, t types.Type) expr {
	typ := i.Analyser.symbolicType(t)
	switch v := typ.(type) {
	case symbolic.PtrT:
		addr := symbolic.NewSymbolicVariable(name, symbolic.IntType)
		i.require(binary(addr, zero, symbolic.LE))
		ref := &symbolic.Ref{Addr: addr, ExprType: v.Elem}
		if _, ok := t.Underlying().(*types.Slice); ok {
			i.slice(ref)
		}
		return ref
	case *symbolic.StructT, symbolic.ArrayT:
		return i.Heap.Read(memory.Root(&symbolic.Ref{Addr: symbolic.NewFreshSymbolicVariable(name, symbolic.IntType), ExprType: typ}))
	default:
		return symbolic.NewSymbolicVariable(name, typ)
	}
}

func (analyser *Analyser) isSatisfiable(pathCondition symbolic.SymbolicExpression) bool {
	if satisfiable, cached := analyser.satisfiable[pathCondition]; cached {
		return satisfiable
	}
	satisfiable := analyser.checkSatisfiability(pathCondition)
	analyser.satisfiable[pathCondition] = satisfiable
	return satisfiable
}

func sessionKey(pathCondition symbolic.SymbolicExpression, terms []symbolic.SymbolicExpression) sessionOpt {
	var key sessionOpt
	for _, expr := range append([]symbolic.SymbolicExpression{pathCondition}, terms...) {
		key.bitvectors = key.bitvectors || symbolic.HasBitwiseOperations(expr)
		key.floats = key.floats || symbolic.HasFloats(expr)
	}
	return key
}

func (analyser *Analyser) checkSatisfiability(pathCondition symbolic.SymbolicExpression) bool {
	_, model := analyser.solve(sessionKey(pathCondition, nil), pathCondition, nil)
	return model != nil
}

func (analyser *Analyser) Concretize(state Interpreter) (args []symbolic.SymbolicExpression, result symbolic.SymbolicExpression, ok bool) {
	frame := state.CallStack[0]
	params := analyser.Function.Params
	terms := make([]symbolic.SymbolicExpression, 0, len(params)+1)
	for _, param := range params {
		value := frame.LocalMemory[param.Name()]
		switch value.(type) {
		case *memory.StructValue, *memory.ArrayValue, *boxed:
			return nil, nil, false
		}
		terms = append(terms, value)
	}
	if state.Panic == nil && frame.ReturnValue != nil {
		switch frame.ReturnValue.(type) {
		case *memory.StructValue, *memory.ArrayValue, *boxed:
			return nil, nil, false
		}
		terms = append(terms, frame.ReturnValue)
	}

	session, model := analyser.modelFor(state.PathCondition, terms)
	if model == nil {
		return nil, nil, false
	}
	values := make([]symbolic.SymbolicExpression, len(terms))
	for i, term := range terms {
		value, err := session.translator.Evaluate(model, term)
		if err != nil {
			panic(err)
		}
		values[i] = value
	}
	if len(values) > len(params) {
		result = values[len(params)]
	}
	return values[:len(params)], result, true
}

func (analyser *Analyser) solve(key sessionOpt, pathCondition symbolic.SymbolicExpression, terms []symbolic.SymbolicExpression) (*solverSession, *z3.Model) {
	exprs := append([]symbolic.SymbolicExpression{pathCondition}, terms...)
	session, ok := analyser.sessions[key]
	if !ok {
		session = newSolverSession(newTranslator(key), !key.floats)
		analyser.sessions[key] = session
	}

	constraints := []symbolic.SymbolicExpression{pathCondition}
	if !key.bitvectors {
		for _, expr := range exprs {
			constraints = append(constraints, symbolic.RangeConstraints(expr, true)...)
		}
	}
	return session, session.solve(constraints)
}

func newTranslator(key sessionOpt) *translator.Z3Translator {
	if key.bitvectors {
		return translator.NewBV64Translator()
	}
	return translator.NewIntTranslator()
}

func (analyser *Analyser) modelFor(condition expr, terms []expr) (*solverSession, *z3.Model) {
	key := sessionKey(condition, terms)
	session, model := analyser.solve(key, condition, terms)
	if model == nil && !key.bitvectors {
		key.bitvectors = true
		session, model = analyser.solve(key, condition, terms)
	}
	return session, model
}
