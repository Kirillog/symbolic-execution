package internal

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"symbolic-execution-course/internal/memory"
	"symbolic-execution-course/internal/symbolic"

	"golang.org/x/tools/go/ssa"
)

type Interpreter struct {
	CallStack     []CallStackFrame
	Analyser      *Analyser
	PathCondition symbolic.SymbolicExpression
	Heap          *memory.SymbolicMemory
	locations     map[*symbolic.Ref]memory.Address
	views         map[*symbolic.Ref]sliceView
	Panic         *PanicInfo
}

type PanicInfo struct {
	Message string
}

type edge struct{ from, to *ssa.BasicBlock }

type CallStackFrame struct {
	edges        map[edge]bool
	Function     *ssa.Function
	LocalMemory  map[string]symbolic.SymbolicExpression
	ReturnValue  symbolic.SymbolicExpression
	ReturnValues []expr
	callResults  map[*ssa.Call][]expr
	call         *ssa.Call

	Block     *ssa.BasicBlock
	PrevBlock *ssa.BasicBlock
	InstrIdx  int

	BlockVisits map[*ssa.BasicBlock]int
}

func (frame *CallStackFrame) enter(block *ssa.BasicBlock) {
	if frame.edges != nil {
		frame.edges[edge{frame.Block, block}] = true
	}
	frame.PrevBlock = frame.Block
	frame.Block = block
	frame.InstrIdx = 0
	frame.BlockVisits[block]++
}

func (interpreter Interpreter) Clone() Interpreter {
	clone := interpreter
	clone.Heap = interpreter.Heap.Clone()
	clone.locations = maps.Clone(interpreter.locations)
	clone.views = maps.Clone(interpreter.views)
	clone.CallStack = make([]CallStackFrame, len(interpreter.CallStack))
	for i, frame := range interpreter.CallStack {
		frame.callResults = maps.Clone(frame.callResults)
		frame.LocalMemory = maps.Clone(frame.LocalMemory)
		frame.edges = maps.Clone(frame.edges)
		frame.BlockVisits = maps.Clone(frame.BlockVisits)
		clone.CallStack[i] = frame
	}
	return clone
}

func (a *Analyser) symbolicType(tpe types.Type) symbolic.ExpressionType {
	switch t := tpe.Underlying().(type) {
	case *types.Pointer:
		return symbolic.PtrT{Elem: a.symbolicType(t.Elem())}
	case *types.Interface:
		return symbolic.PtrT{Elem: symbolic.AddrType}
	case *types.Struct:
		if st := a.structs[t]; st != nil {
			return st
		}
		st := &symbolic.StructT{Name: tpe.String()}
		a.structs[t] = st
		for f := range t.NumFields() {
			st.Fields = append(st.Fields, a.symbolicType(t.Field(f).Type()))
		}
		return st
	case *types.Array:
		return symbolic.ArrayT{Elem: a.symbolicType(t.Elem())}
	case *types.Slice:
		elem := a.symbolicType(t.Elem())
		if a.slices[elem] == nil {
			a.slices[elem] = &symbolic.StructT{Name: "slice", Fields: []symbolic.ExpressionType{symbolic.IntType, symbolic.ArrayT{Elem: elem}}}
		}
		return symbolic.PtrT{Elem: a.slices[elem]}
	}

	basic, ok := tpe.Underlying().(*types.Basic)
	if !ok {
		panic(fmt.Sprintf("unsupported type %s", tpe))
	}
	switch {
	case basic.Info()&types.IsString != 0:
		return symbolic.StringType
	case basic.Info()&types.IsInteger != 0:
		return symbolic.IntType
	case basic.Info()&types.IsBoolean != 0:
		return symbolic.BoolType
	case basic.Info()&types.IsFloat != 0:
		return symbolic.FloatType
	}
	panic(fmt.Sprintf("unsupported type %s", tpe))
}

var binaryOperators = map[token.Token]symbolic.BinaryOperator{
	token.ADD: symbolic.ADD,
	token.SUB: symbolic.SUB,
	token.MUL: symbolic.MUL,
	token.QUO: symbolic.DIV,
	token.REM: symbolic.MOD,
	token.EQL: symbolic.EQ,
	token.NEQ: symbolic.NE,
	token.LSS: symbolic.LT,
	token.LEQ: symbolic.LE,
	token.GTR: symbolic.GT,
	token.GEQ: symbolic.GE,
	token.AND: symbolic.BAND,
	token.OR:  symbolic.BOR,
	token.XOR: symbolic.XOR,
	token.SHL: symbolic.SHL,
	token.SHR: symbolic.SHR,
}

func (interpreter *Interpreter) interpretDynamically(element ssa.Instruction) []Interpreter {
	frame := &interpreter.CallStack[len(interpreter.CallStack)-1]
	frame.InstrIdx++

	switch instr := element.(type) {
	case *ssa.BinOp:
		op, ok := binaryOperators[instr.Op]
		if !ok {
			panic(fmt.Sprintf("unsupported binary operator %s", instr.Op))
		}
		left, right := interpreter.resolveExpression(instr.X), interpreter.resolveExpression(instr.Y)
		if _, boxedValue := left.(*boxed); boxedValue {
			frame.LocalMemory[instr.Name()] = symbolic.NewBoolConstant(op == symbolic.NE)
		} else if _, pointer := left.Type().(symbolic.PtrT); pointer {
			frame.LocalMemory[instr.Name()] = interpreter.comparePointers(left, right, op)
		} else {
			frame.LocalMemory[instr.Name()] = binary(left, right, op)
		}

		if (op == symbolic.DIV || op == symbolic.MOD) && right.Type() == symbolic.IntType && !isNonZeroConstant(right) {
			isZero := symbolic.NewBinaryOperation(right, symbolic.NewIntConstant(0), symbolic.EQ)
			notZero := symbolic.NewLogicalOperation([]symbolic.SymbolicExpression{isZero}, symbolic.NOT)

			panicked := interpreter.assume(isZero)
			panicked.Panic = &PanicInfo{Message: "integer divide by zero"}
			panicked.CallStack[len(panicked.CallStack)-1].Block = nil
			return []Interpreter{interpreter.assume(notZero), panicked}
		}
	case *ssa.UnOp:
		operand := interpreter.resolveExpression(instr.X)
		switch instr.Op {
		case token.MUL:
			addr := interpreter.address(operand)
			frame.LocalMemory[instr.Name()] = interpreter.load(addr)
			return interpreter.nonNil(addr.Ref)
		case token.SUB:
			frame.LocalMemory[instr.Name()] = &symbolic.NegateOperation{Operand: operand}
		case token.NOT:
			frame.LocalMemory[instr.Name()] = symbolic.NewLogicalOperation([]symbolic.SymbolicExpression{operand}, symbolic.NOT)
		case token.XOR:
			frame.LocalMemory[instr.Name()] = symbolic.NewBinaryOperation(operand, symbolic.NewIntConstant(-1), symbolic.XOR)
		default:
			panic(fmt.Sprintf("unsupported unary operator %s", instr.Op))
		}
	case *ssa.Jump:
		frame.enter(frame.Block.Succs[0])
	case *ssa.Phi:
		// все phi блока выполняются одновременно: сначала читаем значения, потом пишем,
		// иначе phi, читающий другой phi того же блока, увидит уже новое значение
		edge := slices.Index(frame.Block.Preds, frame.PrevBlock)
		if edge < 0 {
			panic(fmt.Sprintf("block %s was not entered from %s", frame.Block, frame.PrevBlock))
		}
		var phis []*ssa.Phi
		idx := frame.InstrIdx - 1
		for ; idx < len(frame.Block.Instrs); idx++ {
			phi, ok := frame.Block.Instrs[idx].(*ssa.Phi)
			if !ok {
				break
			}
			phis = append(phis, phi)
		}
		values := make([]symbolic.SymbolicExpression, len(phis))
		for i, phi := range phis {
			values[i] = interpreter.resolveExpression(phi.Edges[edge])
		}
		for i, phi := range phis {
			frame.LocalMemory[phi.Name()] = values[i]
		}
		frame.InstrIdx = idx
	case *ssa.Return:
		for _, r := range instr.Results {
			frame.ReturnValues = append(frame.ReturnValues, interpreter.resolveExpression(r))
		}
		if len(frame.ReturnValues) == 1 {
			frame.ReturnValue = frame.ReturnValues[0]
		}
		frame.Block = nil
		if frame.call != nil {
			interpreter.CallStack = interpreter.CallStack[:len(interpreter.CallStack)-1]
			caller := &interpreter.CallStack[len(interpreter.CallStack)-1]
			if len(frame.ReturnValues) > 1 {
				caller.callResults[frame.call] = frame.ReturnValues
			} else if frame.ReturnValue != nil {
				caller.LocalMemory[frame.call.Name()] = frame.ReturnValue
			}
		}
	case *ssa.Call:
		return interpreter.call(instr)
	case *ssa.Extract:
		frame.LocalMemory[instr.Name()] = frame.callResults[instr.Tuple.(*ssa.Call)][instr.Index]
	case *ssa.MakeInterface:
		frame.LocalMemory[instr.Name()] = &boxed{interpreter.resolveExpression(instr.X), instr.X.Type()}
	case *ssa.Convert:
		frame.LocalMemory[instr.Name()] = interpreter.resolveExpression(instr.X)
	case *ssa.Alloc:
		frame.LocalMemory[instr.Name()] = interpreter.Heap.Allocate(interpreter.Analyser.symbolicType(instr.Type().Underlying().(*types.Pointer).Elem()))
	case *ssa.Field:
		frame.LocalMemory[instr.Name()] = interpreter.resolveExpression(instr.X).(*memory.StructValue).Field(instr.Field)
	case *ssa.FieldAddr:
		addr := interpreter.address(interpreter.resolveExpression(instr.X))
		frame.LocalMemory[instr.Name()] = interpreter.pointer(addr.Field(instr.Field))
		return interpreter.nonNil(addr.Ref)
	case *ssa.Store:
		addr := interpreter.address(interpreter.resolveExpression(instr.Addr))
		states := interpreter.nonNil(addr.Ref)
		states[0].Heap.Write(addr, interpreter.resolveExpression(instr.Val))
		return states
	case *ssa.MakeSlice:
		length, capacity := interpreter.resolveExpression(instr.Len), interpreter.resolveExpression(instr.Cap)
		frame.LocalMemory[instr.Name()] = interpreter.makeSlice(instr.Type(), length, capacity)
		return interpreter.guard(and(binary(length, zero, symbolic.GE), binary(length, capacity, symbolic.LE)), "makeslice: len out of range")
	case *ssa.Slice:
		return interpreter.reslice(instr)
	case *ssa.IndexAddr:
		view := interpreter.sequence(instr.X)
		index := simplify(interpreter.resolveExpression(instr.Index))
		frame.LocalMemory[instr.Name()] = interpreter.pointer(view.element(index))
		return interpreter.bounds(index, view.length)
	case *ssa.Index:
		index := simplify(interpreter.resolveExpression(instr.Index))
		frame.LocalMemory[instr.Name()] = interpreter.resolveExpression(instr.X).(*memory.ArrayValue).Element(index)
		return interpreter.bounds(index, symbolic.NewIntConstant(instr.X.Type().Underlying().(*types.Array).Len()))
	case *ssa.Panic:
		interpreter.Panic = &PanicInfo{Message: panicMessage(instr.X)}
		frame.Block = nil
	case *ssa.If:
		condition := interpreter.resolveExpression(instr.Cond)
		if c, ok := simplify(condition).(*symbolic.BoolConstant); ok {
			target := frame.Block.Succs[0]
			if !c.Value {
				target = frame.Block.Succs[1]
			}
			frame.enter(target)
			break
		}
		negation := symbolic.NewLogicalOperation([]symbolic.SymbolicExpression{condition}, symbolic.NOT)
		return []Interpreter{
			interpreter.branch(condition, frame.Block.Succs[0]),
			interpreter.branch(negation, frame.Block.Succs[1]),
		}
	default:
		panic(fmt.Sprintf("unsupported instruction %s", element))
	}
	return []Interpreter{*interpreter}
}

func (interpreter *Interpreter) assume(condition symbolic.SymbolicExpression) Interpreter {
	clone := interpreter.Clone()
	clone.PathCondition = symbolic.NewLogicalOperation(
		[]symbolic.SymbolicExpression{interpreter.PathCondition, condition}, symbolic.AND)
	return clone
}

func (interpreter *Interpreter) branch(condition symbolic.SymbolicExpression, target *ssa.BasicBlock) Interpreter {
	clone := interpreter.assume(condition)
	frame := &clone.CallStack[len(clone.CallStack)-1]
	frame.enter(target)
	return clone
}

func isNonZeroConstant(expr symbolic.SymbolicExpression) bool {
	constant, ok := expr.(*symbolic.IntConstant)
	return ok && constant.Value != 0
}

func panicMessage(value ssa.Value) string {
	makeInterface, ok := value.(*ssa.MakeInterface)
	if !ok {
		return ""
	}
	if text, ok := makeInterface.X.(*ssa.Const); ok && text.Value != nil && text.Value.Kind() == constant.String {
		return constant.StringVal(text.Value)
	}
	return ""
}

func (interpreter *Interpreter) resolveExpression(value ssa.Value) symbolic.SymbolicExpression {
	switch value := value.(type) {
	case *ssa.Const:
		if value.IsNil() {
			return memory.Zero(interpreter.Analyser.symbolicType(value.Type()))
		}
		switch interpreter.Analyser.symbolicType(value.Type()) {
		case symbolic.StringType:
			return &symbolic.StringConstant{Value: constant.StringVal(value.Value)}
		case symbolic.IntType:
			return symbolic.NewIntConstant(value.Int64())
		case symbolic.BoolType:
			return symbolic.NewBoolConstant(constant.BoolVal(value.Value))
		case symbolic.FloatType:
			float, _ := constant.Float64Val(value.Value)
			return symbolic.NewFloatConstant(float)
		}
	default:
		frame := interpreter.CallStack[len(interpreter.CallStack)-1]
		if expr, ok := frame.LocalMemory[value.Name()]; ok {
			return expr
		}
	}
	panic(fmt.Sprintf("cannot resolve value %s", value))
}

type expr = symbolic.SymbolicExpression
type boxed struct {
	symbolic.SymbolicExpression
	dynamic types.Type
}

const maxCallDepth = 50

func newFrame(fn *ssa.Function) CallStackFrame {
	return CallStackFrame{
		Function:    fn,
		Block:       fn.Blocks[0],
		BlockVisits: map[*ssa.BasicBlock]int{fn.Blocks[0]: 1},
		LocalMemory: make(map[string]expr),
		callResults: make(map[*ssa.Call][]expr),
	}
}

func (i *Interpreter) call(c *ssa.Call) []Interpreter {
	common := c.Common()
	if b, ok := common.Value.(*ssa.Builtin); ok {
		view := i.sequence(common.Args[0])
		var result expr
		switch b.Name() {
		case "len":
			result = view.length
		case "cap":
			result = view.capacity
		case "append":
			return i.appendSlice(c, view, i.sequence(common.Args[1]))
		default:
			panic("unsupported builtin " + b.Name())
		}
		i.CallStack[len(i.CallStack)-1].LocalMemory[c.Name()] = result
		return []Interpreter{*i}
	}
	if len(i.CallStack) >= maxCallDepth {
		return nil
	}
	fn := common.StaticCallee()
	var args []expr
	if common.IsInvoke() {
		receiver, ok := i.resolveExpression(common.Value).(*boxed)
		if !ok {
			return i.fail("nil interface method call")
		}
		fn = c.Parent().Prog.LookupMethod(receiver.dynamic, common.Method.Pkg(), common.Method.Name())
		args = append(args, receiver.SymbolicExpression)
	}
	for _, arg := range common.Args {
		args = append(args, i.resolveExpression(arg))
	}
	frame := newFrame(fn)
	frame.call = c
	for j, p := range fn.Params {
		frame.LocalMemory[p.Name()] = args[j]
	}
	i.CallStack = append(i.CallStack, frame)
	return []Interpreter{*i}
}

var zero = symbolic.NullAddr

func simplify(value expr) expr {
	b, ok := value.(*symbolic.BinaryOperation)
	if !ok {
		return value
	}
	x, ok := simplify(b.Left).(*symbolic.IntConstant)
	if !ok {
		return value
	}
	y, ok := simplify(b.Right).(*symbolic.IntConstant)
	if !ok {
		return value
	}
	l, r := x.Value, y.Value
	switch b.Operator {
	case symbolic.ADD:
		return symbolic.NewIntConstant(l + r)
	case symbolic.SUB:
		return symbolic.NewIntConstant(l - r)
	case symbolic.MUL:
		return symbolic.NewIntConstant(l * r)
	case symbolic.MOD:
		if r != 0 {
			return symbolic.NewIntConstant(l % r)
		}
	case symbolic.EQ:
		return symbolic.NewBoolConstant(l == r)
	case symbolic.NE:
		return symbolic.NewBoolConstant(l != r)
	case symbolic.LT:
		return symbolic.NewBoolConstant(l < r)
	case symbolic.LE:
		return symbolic.NewBoolConstant(l <= r)
	case symbolic.GT:
		return symbolic.NewBoolConstant(l > r)
	case symbolic.GE:
		return symbolic.NewBoolConstant(l >= r)
	}
	return value
}

func binary(x, y expr, op symbolic.BinaryOperator) expr { return symbolic.NewBinaryOperation(x, y, op) }

func (i *Interpreter) comparePointers(x, y expr, op symbolic.BinaryOperator) expr {
	if _, ok := y.(*boxed); ok {
		return symbolic.NewBoolConstant(op == symbolic.NE)
	}
	a, b := i.address(x), i.address(y)
	if a.Slot != b.Slot || len(a.Indices) != len(b.Indices) || a.Ref.Type() != b.Ref.Type() {
		return symbolic.NewBoolConstant(op == symbolic.NE)
	}
	same := binary(a.Ref, b.Ref, symbolic.EQ)
	for j, index := range a.Indices {
		same = and(same, binary(index, b.Indices[j], symbolic.EQ))
	}
	if op == symbolic.NE {
		return symbolic.NewLogicalOperation([]expr{same}, symbolic.NOT)
	}
	return same
}

func and(xs ...expr) expr { return symbolic.NewLogicalOperation(xs, symbolic.AND) }

func (i *Interpreter) require(cond expr) { i.PathCondition = and(i.PathCondition, cond) }

func (i *Interpreter) fail(message string) []Interpreter {
	i.Panic = &PanicInfo{Message: message}
	i.CallStack[len(i.CallStack)-1].Block = nil
	return []Interpreter{*i}
}

func (i *Interpreter) guard(cond expr, message string) []Interpreter {
	bad := i.assume(symbolic.NewLogicalOperation([]expr{cond}, symbolic.NOT))
	i.require(cond)
	return append([]Interpreter{*i}, bad.fail(message)...)
}

func (i *Interpreter) nonNil(ref *symbolic.Ref) []Interpreter {
	if isNonZeroConstant(ref.Addr) {
		return []Interpreter{*i}
	}
	return i.guard(binary(ref, memory.Zero(ref.Type()), symbolic.NE), "invalid memory address or nil pointer dereference")
}

func (i *Interpreter) bounds(index, length expr) []Interpreter {
	return i.guard(and(binary(index, zero, symbolic.GE), binary(index, length, symbolic.LT)), "index out of range")
}

func (i *Interpreter) pointer(addr memory.Address) *symbolic.Ref {
	ref := &symbolic.Ref{Addr: addr.Ref.Addr, ExprType: addr.Elem}
	i.locations[ref] = addr
	return ref
}

func (i *Interpreter) address(x expr) memory.Address {
	ref, ok := x.(*symbolic.Ref)
	if !ok {
		ref = &symbolic.Ref{Addr: x, ExprType: x.Type().(symbolic.PtrT).Elem}
	}
	if addr, ok := i.locations[ref]; ok {
		return addr
	}
	return memory.Root(ref)
}

func (i *Interpreter) load(addr memory.Address) expr {
	value := i.Heap.Read(addr)
	access, ok := value.(*symbolic.ArrayAccess)
	if !ok {
		return value
	}
	if _, pointer := value.Type().(symbolic.PtrT); !pointer {
		return value
	}
	var region expr = access.Array
	for {
		parent, nested := region.(*symbolic.ArrayAccess)
		if !nested {
			break
		}
		region = parent.Array
	}
	if _, input := region.(*symbolic.SymbolicVariable); input {
		i.require(&symbolic.BinaryOperation{Left: value, Right: zero, Operator: symbolic.LE})
	}
	return value
}

type sliceView struct {
	data                     memory.Address
	offset, length, capacity expr
}

func (v sliceView) element(index expr) memory.Address {
	if v.offset != zero {
		index = binary(v.offset, index, symbolic.ADD)
	}
	return v.data.Element(simplify(index))
}

func (i *Interpreter) slice(x expr) sliceView {
	ref := i.address(x).Ref
	if v, ok := i.views[ref]; ok {
		return v
	}
	length := i.Heap.GetFieldValue(ref, 0)
	if ref.Addr == zero {
		length = zero
	}
	nonNil := binary(ref, memory.Zero(ref.Type()), symbolic.NE)
	i.require(and(binary(length, zero, symbolic.GE), symbolic.NewLogicalOperation([]expr{nonNil, binary(length, zero, symbolic.EQ)}, symbolic.OR)))
	v := sliceView{memory.Root(ref).Field(1), zero, length, length}
	i.views[ref] = v
	return v
}

func (i *Interpreter) sequence(x ssa.Value) sliceView {
	value := i.resolveExpression(x)
	if p, ok := x.Type().Underlying().(*types.Pointer); ok {
		n := symbolic.NewIntConstant(p.Elem().Underlying().(*types.Array).Len())
		return sliceView{i.address(value), zero, n, n}
	}
	return i.slice(value)
}

func (i *Interpreter) makeSlice(t types.Type, length, capacity expr) *symbolic.Ref {
	ref := i.Heap.Allocate(i.Analyser.symbolicType(t).(symbolic.PtrT).Elem)
	i.Heap.AssignField(ref, 0, length)
	i.views[ref] = sliceView{memory.Root(ref).Field(1), zero, length, capacity}
	return ref
}

func (i *Interpreter) reslice(s *ssa.Slice) []Interpreter {
	v := i.sequence(s.X)
	low, high, maxIndex := expr(zero), v.length, v.capacity
	if s.Low != nil {
		low = i.resolveExpression(s.Low)
	}
	if s.High != nil {
		high = i.resolveExpression(s.High)
	}
	if s.Max != nil {
		maxIndex = i.resolveExpression(s.Max)
	}
	var result expr
	if s.Low == nil && s.High == nil && s.Max == nil && types.Identical(s.Type(), s.X.Type()) {
		result = i.resolveExpression(s.X)
	} else {
		length := binary(high, low, symbolic.SUB)
		if low == zero {
			length = high
		}
		capacity := binary(maxIndex, low, symbolic.SUB)
		ref := i.makeSlice(s.Type(), length, capacity)
		offset := v.offset
		if low != zero {
			offset = binary(offset, low, symbolic.ADD)
		}
		i.views[ref] = sliceView{v.data, offset, length, capacity}
		result = ref
	}
	i.CallStack[len(i.CallStack)-1].LocalMemory[s.Name()] = result
	return i.guard(and(binary(low, zero, symbolic.GE), binary(low, high, symbolic.LE), binary(high, maxIndex, symbolic.LE), binary(maxIndex, v.capacity, symbolic.LE)), "slice bounds out of range")
}

func (i *Interpreter) appendSlice(c *ssa.Call, dst, src sliceView) []Interpreter {
	count, ok := simplify(src.length).(*symbolic.IntConstant)
	if !ok {
		var states []Interpreter
		for n := int64(0); n < maxBlockVisits; n++ {
			size := symbolic.NewIntConstant(n)
			branch := i.assume(binary(src.length, size, symbolic.EQ))
			fixed := src
			fixed.length = size
			states = append(states, branch.appendSlice(c, dst, fixed)...)
		}
		return states
	}
	if count.Value == 0 {
		i.CallStack[len(i.CallStack)-1].LocalMemory[c.Name()] = i.resolveExpression(c.Common().Args[0])
		return []Interpreter{*i}
	}
	if count.Value < 0 {
		return nil
	}
	length := simplify(binary(dst.length, count, symbolic.ADD))
	fits := binary(length, dst.capacity, symbolic.LE)
	values := make([]expr, count.Value)
	for j := range values {
		values[j] = i.Heap.Read(src.element(symbolic.NewIntConstant(int64(j))))
	}
	var states []Interpreter
	for _, reuse := range []bool{true, false} {
		cond := fits
		if !reuse {
			cond = symbolic.NewLogicalOperation([]expr{fits}, symbolic.NOT)
		}
		if known, ok := simplify(fits).(*symbolic.BoolConstant); ok && known.Value != reuse {
			continue
		}
		state := i.assume(cond)
		ref := state.makeSlice(c.Type(), length, length)
		out := state.views[ref]
		if reuse {
			out = dst
			out.length = length
		} else {
			state.Heap.Write(out.data, state.Heap.Read(dst.data))
			out.offset = dst.offset
		}
		state.views[ref] = out
		for j, value := range values {
			index := binary(dst.length, symbolic.NewIntConstant(int64(j)), symbolic.ADD)
			state.Heap.Write(out.element(index), value)
		}
		state.CallStack[len(state.CallStack)-1].LocalMemory[c.Name()] = ref
		states = append(states, state)
	}
	return states
}
