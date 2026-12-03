package main

import (
	"go/types"
	"slices"
	"testing"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestPostgresStoreMethodsHaveProductionCallers(t *testing.T) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || packages.PrintErrors(pkgs) != 0 {
		t.Fatal("could not load the production command")
	}
	storePkg := pkgs[0].Imports["github.com/mithileshchellappan/pushboy/internal/storage"]
	storeType := storePkg.Types.Scope().Lookup("PostgresStore").Type()
	methods := types.NewMethodSet(types.NewPointer(storeType))
	uncalled := make(map[types.Object]bool)
	for method := range methods.Methods() {
		if method.Obj().Exported() {
			uncalled[method.Obj()] = true
		}
	}

	program, commands := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	program.Build()
	command := commands[0]
	roots := []*ssa.Function{command.Func("main"), command.Func("init")}
	graph := rta.Analyze(roots, true).CallGraph

	// Follow call edges from the command. RTA's Reachable set alone also includes
	// exported methods of types that can be inspected via reflection.
	seen := make(map[*callgraph.Node]bool)
	var visit func(*callgraph.Node)
	visit = func(node *callgraph.Node) {
		if seen[node] {
			return
		}
		seen[node] = true
		delete(uncalled, node.Func.Object())
		for _, edge := range node.Out {
			if edge.Site != nil {
				visit(edge.Callee)
			}
		}
	}
	for _, root := range roots {
		visit(graph.Nodes[root])
	}

	var names []string
	for method := range uncalled {
		names = append(names, method.Name())
	}
	slices.Sort(names)
	for _, name := range names {
		t.Errorf("(*PostgresStore).%s has no caller reachable from the production command", name)
	}
}
