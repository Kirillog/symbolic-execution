package internal

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeneratedPackage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/fixture\n\ngo 1.22\n")
	write("types.go", `package fixture
 type Node struct { Next *Node; Value int }
 `)
	write("ops.go", `package fixture
 func (n *Node) Update(x int) *Node {
   n.Value=x
   n.Next=n
   return n
 }
 func Alias(a,b *Node) int {
   a.Value=1
   b.Value=2
   if a.Value==2 {return 1}
   return 0
 }
 func Nested(a [][]int) [][]int {
   if len(a)==0 || len(a[0])==0 {return nil}
   if a[0][0]==7 {a[0][0]++}
   return a
 }
 `)
	write("ops_test.go", "package fixture; var _ = missingSymbol")
	GenerateTestFile(filepath.Join(dir, "ops.go"))
	cmd := exec.Command("go", "test", "-v", "-cover", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "coverage: 100.0%") {
		t.Fatalf("generated tests: %v\n%s", err, out)
	}
}
