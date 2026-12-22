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
	Panic         *PanicInfo
}

type PanicInfo struct {
	Message string
}

type CallStackFrame struct {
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
	frame.PrevBlock = frame.Block
	frame.Block = block
	frame.InstrIdx = 0
	frame.BlockVisits[block]++
}

func (interpreter Interpreter) Clone() Interpreter {
	clone := interpreter
	clone.Heap = interpreter.Heap.Clone()
	clone.locations = maps.Clone(interpreter.locations)
	clone.CallStack = make([]CallStackFrame, len(interpreter.CallStack))
	for i, frame := range interpreter.CallStack {
		frame.callResults = maps.Clone(frame.callResults)
		frame.LocalMemory = maps.Clone(frame.LocalMemory)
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
		if _, pointer := left.Type().(symbolic.PtrT); pointer {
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
	case *ssa.Panic:
		interpreter.Panic = &PanicInfo{Message: panicMessage(instr.X)}
		frame.Block = nil
	case *ssa.If:
		condition := interpreter.resolveExpression(instr.Cond)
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
	if len(i.CallStack) >= maxCallDepth {
		return nil
	}
	fn := common.StaticCallee()
	var args []expr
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

func binary(x, y expr, op symbolic.BinaryOperator) expr { return symbolic.NewBinaryOperation(x, y, op) }

func (i *Interpreter) comparePointers(x, y expr, op symbolic.BinaryOperator) expr {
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
