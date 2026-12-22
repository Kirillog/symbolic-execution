// Package ssa предоставляет функции для построения SSA представления
package ssa

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Builder отвечает за построение SSA из исходного кода Go
type Builder struct {
	fset *token.FileSet
}

// NewBuilder создаёт новый экземпляр Builder
func NewBuilder() *Builder {
	return &Builder{
		fset: token.NewFileSet(),
	}
}

// TODO: Реализуйте следующие методы в рамках домашнего задания

// ParseAndBuildSSA парсит исходный код Go и создаёт SSA представление
// Возвращает SSA программу и функцию по имени
func (b *Builder) ParseAndBuildSSA(source string, funcName string) (*ssa.Function, error) {
	// TODO: Реализовать
	// Шаги:
	// 1. Парсинг исходного кода с помощью go/parser
	// 2. Создание SSA программы
	// 3. Поиск нужной функции по имени

	f, err := parser.ParseFile(b.fset, "source.go", source, parser.AllErrors)
	if err != nil {
		return nil, fmt.Errorf("cannot parse source: %w", err)
	}
	pkg, _, err := b.build([]*ast.File{f})
	if err != nil {
		return nil, err
	}
	fn := pkg.Func(funcName)
	if fn == nil {
		return nil, fmt.Errorf("function %s not found", funcName)
	}
	return fn, nil

	// Подсказки:
	// - Используйте parser.ParseFile для парсинга
	// - Создайте packages.Config и загрузите пакет
	// - Используйте ssautil.CreateProgram для создания SSA
	// - Найдите функцию в SSA программе
}

func (b *Builder) build(files []*ast.File) (*ssa.Package, *types.Info, error) {
	name := files[0].Name.Name
	pkg := types.NewPackage(name, name)
	config := &types.Config{Importer: importer.Default()}
	return ssautil.BuildPackage(config, b.fset, pkg, files, ssa.SanityCheckFunctions)
}

func (b *Builder) BuildFile(path string) (string, []*ssa.Function, error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	src, err := build.Default.ImportDir(dir, 0)
	if err != nil {
		return "", nil, err
	}
	var files []*ast.File
	var target *ast.File
	for _, file := range src.GoFiles {
		f, err := parser.ParseFile(b.fset, filepath.Join(dir, file), nil, parser.AllErrors)
		if err != nil {
			return "", nil, err
		}
		files = append(files, f)
		if file == name {
			target = f
		}
	}
	if target == nil {
		return "", nil, fmt.Errorf("%s is not a buildable Go source file", path)
	}
	pkg, info, err := b.build(files)
	if err != nil {
		return "", nil, err
	}
	var functions []*ssa.Function
	for _, decl := range target.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name == "init" || fn.Name.Name == "_" {
			continue
		}
		obj := info.Defs[fn.Name].(*types.Func)
		functions = append(functions, pkg.Prog.FuncValue(obj))
	}
	return src.Name, functions, nil
}
