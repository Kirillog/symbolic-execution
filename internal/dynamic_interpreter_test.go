package internal

import (
	"fmt"
	"os"
	"slices"
	"testing"
)

func TestDynamicInterpreter(t *testing.T) {
	src, err := os.ReadFile("../homework6/examples/test_functions.go")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ call, want string }{
		{"testRecursive(4)", "24"},
		{"testMutualRecursion(7)", "false"},
		{"testArrayOperations(3)", "33"},
		{"testSliceDynamic(5)", "10"},
		{"testStructOperations(1,8,5,2)", "24"},
		{"testPointers(3)", "12"},
		{"testPointerParameters(8,-1)", "7"},
		{"testComplexLoop(2)", "2"},
		{"testMultipleReturnValues(2,7)", "-5"},
		{"testInterface(Square{6},2)", "72"},
		{"testErrorHandling(42,0)", "0"},
		{"testMixedConditions([]int{1},nil,1)", "false"},
		{"testTreeStructure([]int{2,3,7})", "12"},
		{"comprehensiveTest(3,1,true)", "9"},
	}
	for _, tc := range cases {
		t.Run(tc.call, func(t *testing.T) {
			typ := "int"
			if tc.want == "false" {
				typ = "bool"
			}
			source := fmt.Sprintf("%s\nfunc entry() %s { return %s }", src, typ, tc.call)
			states := Analyse(source, "entry")
			if len(states) != 1 || states[0].Panic != nil || len(states[0].CallStack) != 1 {
				t.Fatalf("expected one normal return, got %d paths", len(states))
			}
			_, result, ok := states[0].Analyser.Concretize(states[0])
			if !ok || fmt.Sprint(result) != tc.want {
				t.Fatalf("got %v, want %s", result, tc.want)
			}
		})
	}
}

func TestCallPaths(t *testing.T) {
	src := `package main
 type pair struct{a,b int}
 func update(p *int, x bool) { if x {*p=7} else {*p=9} }
 func branch(x bool)int{p:=pair{1,2};update(&p.b,x);return p.a+p.b}
 func access(a []int, i int)int{return a[i]}
 func caller(i int)int{return 1+access([]int{3},i)}
 func alias(p,q *pair)int{p.a=1;q.a=2;if p.a==2{return 2};return 1}
 func shared()int{a:=make([]int,1,3); b:=append(a,7); b[0]=4;return a[0]+a[:2][1]}
 func distinct()bool{var p pair;return &p.a!=&p.b}
 func infinite(){infinite()}
 `
	for name, want := range map[string][]string{
		"shared":   {"11"},
		"distinct": {"true"},
		"branch":   {"8", "10"},
		"caller":   {"4", "panic"},
		"alias":    {"1", "2", "panic", "panic"},
		"infinite": {},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, state := range Analyse(src, name) {
				if state.Panic != nil {
					got = append(got, "panic")
					continue
				}
				_, r, ok := state.Analyser.Concretize(state)
				if !ok {
					t.Fatal("no model")
				}
				got = append(got, fmt.Sprint(r))
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}
