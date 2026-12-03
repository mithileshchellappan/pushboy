package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestConfigFieldsAreReadByProductionCode(t *testing.T) {
	const configPath = "github.com/mithileshchellappan/pushboy/internal/config"
	pkgs, err := packages.Load(&packages.Config{
		Dir:  "../..",
		Mode: packages.LoadSyntax,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) != 0 {
		t.Fatal("could not load production packages")
	}

	var configFields *types.Struct
	for _, pkg := range pkgs {
		if pkg.PkgPath == configPath {
			object := pkg.Types.Scope().Lookup("Config")
			if object == nil {
				t.Fatal("internal/config has no Config type")
			}
			configFields, _ = object.Type().Underlying().(*types.Struct)
			break
		}
	}
	if configFields == nil || configFields.NumFields() == 0 {
		t.Fatal("could not load the internal/config.Config fields")
	}

	read := make(map[*types.Var]bool)
	for _, pkg := range pkgs {
		if pkg.PkgPath == configPath {
			continue
		}
		writes := make(map[*ast.SelectorExpr]bool)
		markWrite := func(target ast.Expr) {
			if selector, ok := ast.Unparen(target).(*ast.SelectorExpr); ok {
				writes[selector] = true
			}
		}
		for _, file := range pkg.Syntax {
			ast.Inspect(file, func(node ast.Node) bool {
				switch stmt := node.(type) {
				case *ast.AssignStmt:
					if stmt.Tok == token.ASSIGN {
						for _, target := range stmt.Lhs {
							markWrite(target)
						}
					}
				case *ast.RangeStmt:
					if stmt.Tok == token.ASSIGN {
						markWrite(stmt.Key)
						markWrite(stmt.Value)
					}
				}
				return true
			})
		}
		for node, selection := range pkg.TypesInfo.Selections {
			if selection.Kind() == types.FieldVal && !writes[node] {
				read[selection.Obj().(*types.Var)] = true
			}
		}
	}

	for index := 0; index < configFields.NumFields(); index++ {
		field := configFields.Field(index)
		if !read[field] {
			t.Errorf("config.Config.%s is never read by production code outside internal/config", field.Name())
		}
	}
}
