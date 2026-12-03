package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeEnvMatchesDocumentation(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "config.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	runtime := make(map[string]bool)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || !isEnvRead(call.Fun) {
				return true
			}
			switch key := call.Args[0].(type) {
			case *ast.BasicLit:
				value, err := strconv.Unquote(key.Value)
				if err != nil {
					t.Fatal(err)
				}
				runtime[value] = true
				return true
			case *ast.Ident:
				params := fn.Type.Params.List
				if isEnvRead(fn.Name) && len(params) > 0 && len(params[0].Names) > 0 && params[0].Names[0].Name == key.Name {
					return true
				}
			}
			t.Errorf("%s reads an environment variable without a literal key; forward the first parameter from a get*Env helper instead", fn.Name)
			return true
		})
	}
	if len(runtime) == 0 {
		t.Fatal("no runtime environment variables found in config.go")
	}

	for _, doc := range []struct {
		path    string
		pattern string
	}{
		{"../../README.md", "(?m)^\\| `([A-Z][A-Z0-9_]*)` \\|"},
		{"../../.env.example", "(?m)^(?:#[ \\t]*)?([A-Z][A-Z0-9_]*)="},
	} {
		t.Run(doc.path, func(t *testing.T) {
			data, err := os.ReadFile(doc.path)
			if err != nil {
				t.Fatal(err)
			}
			documented := make(map[string]bool)
			for _, match := range regexp.MustCompile(doc.pattern).FindAllSubmatch(data, -1) {
				key := string(match[1])
				if documented[key] {
					t.Errorf("duplicate entry for %s", key)
				}
				documented[key] = true
			}
			var discrepancies []string
			for key := range runtime {
				if !documented[key] {
					discrepancies = append(discrepancies, "missing runtime setting "+key)
				}
			}
			for key := range documented {
				if !runtime[key] {
					discrepancies = append(discrepancies, "setting not read by config.Load: "+key)
				}
			}
			slices.Sort(discrepancies)
			for _, message := range discrepancies {
				t.Error(message)
			}
		})
	}
}

// Env access uses os directly or helpers named get*Env that take the key first.
func isEnvRead(expr ast.Expr) bool {
	switch expr := expr.(type) {
	case *ast.SelectorExpr:
		pkg, ok := expr.X.(*ast.Ident)
		return ok && pkg.Name == "os" && (expr.Sel.Name == "Getenv" || expr.Sel.Name == "LookupEnv")
	case *ast.Ident:
		return strings.HasPrefix(expr.Name, "get") && strings.HasSuffix(expr.Name, "Env")
	default:
		return false
	}
}
