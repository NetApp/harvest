package template

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
)

const (
	harvestModule    = "github.com/netapp/harvest/v2/"
	collectorsModule = harvestModule + "cmd/collectors"
)

// sourceScanner scans a plugin type's Go source for literal SetLabel("name", ...) calls, following
// calls and function values into same-package functions and cmd/collectors helpers (such as
// collectors.SetNameservice).
//
// Because it inspects AST syntax without type information:
//   - Computed label names are not found; plugins declare those via LabelProvider.
//   - Methods on other types (including promoted methods from embedded types) are not followed.
//   - Metric.SetLabel("name", ...) is not distinguished from Instance.SetLabel("name", ...).
type sourceScanner struct {
	repoRoot string
	packages map[string]*goPackage
	results  map[string]typeResult
}

type typeResult struct {
	labels []string
	err    error
}

type goPackage struct {
	funcs   map[string]*ast.FuncDecl            // package-level functions by name
	methods map[string]map[string]*ast.FuncDecl // receiver type => method name => method
	imports map[*ast.FuncDecl]map[string]string // a declaration's file imports: name => path
}

func newSourceScanner(repoRoot string) *sourceScanner {
	return &sourceScanner{
		repoRoot: repoRoot,
		packages: make(map[string]*goPackage),
		results:  make(map[string]typeResult),
	}
}

// pluginLabels returns the literal labels set by the code of p's concrete type.
func (s *sourceScanner) pluginLabels(p plugin.Plugin) ([]string, error) {
	typ := reflect.TypeOf(p)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return s.typeLabels(typ.PkgPath(), typ.Name())
}

// typeLabels returns the sorted, deduplicated literal labels set by the methods of the named type,
// and by the functions they call.
func (s *sourceScanner) typeLabels(pkgPath, typeName string) ([]string, error) {
	key := pkgPath + "." + typeName
	if res, ok := s.results[key]; ok {
		return res.labels, res.err
	}
	pkg, err := s.load(pkgPath)
	if err != nil {
		return nil, err
	}
	methods := pkg.methods[typeName]
	if len(methods) == 0 {
		return nil, fmt.Errorf("no methods of %s found in the source of %s", typeName, pkgPath)
	}
	w := &labelWalk{
		scanner: s,
		visited: make(map[*ast.FuncDecl]bool),
	}
	for _, fd := range methods {
		w.visit(pkg, fd)
	}
	slices.Sort(w.labels)
	res := typeResult{
		labels: slices.Clip(slices.Compact(w.labels)),
		err:    errors.Join(w.errs...),
	}
	s.results[key] = res
	return res.labels, res.err
}

// load parses and caches the non-test Go files of pkgPath.
func (s *sourceScanner) load(pkgPath string) (*goPackage, error) {
	if pkg, ok := s.packages[pkgPath]; ok {
		return pkg, nil
	}
	if !strings.HasPrefix(pkgPath, harvestModule) {
		return nil, fmt.Errorf("package %s is not part of harvest", pkgPath)
	}
	dir := filepath.Join(s.repoRoot, strings.TrimPrefix(pkgPath, harvestModule))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	pkg := &goPackage{
		funcs:   make(map[string]*ast.FuncDecl),
		methods: make(map[string]map[string]*ast.FuncDecl),
		imports: make(map[*ast.FuncDecl]map[string]string),
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		imports := fileImports(file)
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			pkg.imports[fd] = imports
			if fd.Recv == nil {
				pkg.funcs[fd.Name.Name] = fd
				continue
			}
			recv, _ := receiver(fd)
			if recv == "" {
				continue
			}
			if pkg.methods[recv] == nil {
				pkg.methods[recv] = make(map[string]*ast.FuncDecl)
			}
			pkg.methods[recv][fd.Name.Name] = fd
		}
	}
	s.packages[pkgPath] = pkg
	return pkg, nil
}

type labelWalk struct {
	scanner *sourceScanner
	visited map[*ast.FuncDecl]bool
	labels  []string
	errs    []error
}

// visit collects literal labels set in fd and in any functions fd calls or passes as arguments.
// Unreadable cmd/collectors imports are recorded in w.errs.
func (w *labelWalk) visit(pkg *goPackage, fd *ast.FuncDecl) {
	if w.visited[fd] {
		return
	}
	w.visited[fd] = true

	recvType, recvName := receiver(fd)
	locals := localNames(fd)
	// follow visits the same-package function id unless shadowed by a local declaration.
	follow := func(id *ast.Ident) {
		if locals[id.Name] {
			return
		}
		if callee := pkg.funcs[id.Name]; callee != nil {
			w.visit(pkg, callee)
		}
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if label, ok := literalLabel(n); ok {
				w.labels = append(w.labels, label)
			}
			if id, ok := n.Fun.(*ast.Ident); ok { // a call of a package function
				follow(id)
			}
			for _, arg := range n.Args { // a package function passed as an argument, such as a callback
				if id, ok := arg.(*ast.Ident); ok {
					follow(id)
				}
			}
		case *ast.SelectorExpr:
			x, ok := n.X.(*ast.Ident)
			if !ok {
				return true
			}
			if recvName != "" && x.Name == recvName { // v.method on the plugin's own type
				if callee := pkg.methods[recvType][n.Sel.Name]; callee != nil {
					w.visit(pkg, callee)
				}
				return false
			}
			if locals[x.Name] { // local variable shadowing an import
				return false
			}
			// imported cmd/collectors function (e.g., collectors.SetNameservice)
			importPath, ok := pkg.imports[fd][x.Name]
			if !ok || !strings.HasPrefix(importPath, collectorsModule) {
				return false
			}
			other, err := w.scanner.load(importPath)
			if err != nil {
				w.errs = append(w.errs, fmt.Errorf("%s.%s: %w", x.Name, n.Sel.Name, err))
				return false
			}
			if callee := other.funcs[n.Sel.Name]; callee != nil {
				w.visit(other, callee)
			}
			return false
		}
		return true
	})
}

// literalLabel returns "name" from SetLabel("name", ...), setLabel("name", ...),
// x.SetLabel("name", ...) or QosSetLabel("name", ...).
func literalLabel(call *ast.CallExpr) (string, bool) {
	var name string
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		name = fn.Name
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	}
	if !strings.HasSuffix(name, "SetLabel") && !strings.HasSuffix(name, "setLabel") {
		return "", false
	}
	if len(call.Args) == 0 {
		return "", false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	label, err := strconv.Unquote(lit.Value)
	return label, err == nil
}

func fileImports(file *ast.File) map[string]string {
	imports := make(map[string]string, len(file.Imports))
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = path
	}
	return imports
}

// receiver returns (T, varName) for a method declared on T, *T or a generic T[P], and ("", "") for a function.
func receiver(fd *ast.FuncDecl) (string, string) {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return "", ""
	}
	field := fd.Recv.List[0]
	expr := field.Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	switch generic := expr.(type) { // T[P] or T[P, Q]
	case *ast.IndexExpr:
		expr = generic.X
	case *ast.IndexListExpr:
		expr = generic.X
	}
	id, ok := expr.(*ast.Ident)
	if !ok {
		return "", ""
	}
	var varName string
	if len(field.Names) > 0 {
		varName = field.Names[0].Name
	}
	return id.Name, varName
}

// localNames returns all identifiers declared in fd (receiver, parameters, results, and body
// declarations, including closures). Block scope is ignored, so any declaration in fd shadows
// package-level names across the entire function.
func localNames(fd *ast.FuncDecl) map[string]bool {
	names := make(map[string]bool)
	addFields := func(fields *ast.FieldList) {
		if fields == nil {
			return
		}
		for _, field := range fields.List {
			for _, name := range field.Names {
				names[name.Name] = true
			}
		}
	}
	addIdent := func(e ast.Expr) {
		if id, ok := e.(*ast.Ident); ok {
			names[id.Name] = true
		}
	}
	addFields(fd.Recv)
	addFields(fd.Type.Params)
	addFields(fd.Type.Results)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					addIdent(lhs)
				}
			}
		case *ast.ValueSpec:
			for _, name := range n.Names {
				names[name.Name] = true
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				addIdent(n.Key)
				addIdent(n.Value)
			}
		case *ast.FuncLit:
			addFields(n.Type.Params)
			addFields(n.Type.Results)
		}
		return true
	})
	return names
}

func TestSourceScannerFollowsCalls(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "cmd/collectors/shared.go", `package collectors

func Shared(i *Instance) {
	i.SetLabel("shared_label", "x")
}

func Unused(i *Instance) {
	i.SetLabel("unused_shared_label", "x")
}

func Value(i *Instance) {
	i.SetLabel("shared_value_label", "x")
}
`)
	writeTestFile(t, root, "cmd/collectors/demo/plugins/demo/demo.go", `package demo

import "github.com/netapp/harvest/v2/cmd/collectors"

type Demo struct{}

func (d *Demo) Run(i *Instance, name string) {
	i.SetLabel("run_label", "x")
	i.SetLabel("run_label", "y") // duplicate literal is reported once
	i.SetLabel(name+"_computed", "x")
	setLabel := func(label, val string) {
		i.SetLabel(label, val)
	}
	setLabel("closure_label", "x")
	d.helper(i)
	local(i)
	collectors.Shared(i)
	collectors.QosSetLabel("qos_label", nil, i, "x", nil)
	forEach(i, d.callback)       // method value
	forEach(i, localCallback)    // function value
	forEach(i, collectors.Value) // function value from another package
	d.cache.Apply(i)             // a method of another type: not followed
	Apply(i)                     // the function, not the generic method of the same name

	legacy := i.GetLabels() // local shadowing package func legacy
	use(legacy)
	_ = options{dead: true} // struct key matching package func dead
}

func (d *Demo) shadow(stale string) {
	use(stale) // parameter shadowing package func stale
}

func (d *Demo) shadowImport(collectors *Instance) {
	collectors.Unused(nil) // a parameter that shadows the collectors import: not followed
}

func (d *Demo) callback(i *Instance) {
	i.SetLabel("callback_label", "x")
}

func (d *Demo) helper(i *Instance) {
	i.SetLabel("helper_label", "x")
	d.helper(i) // recursion must not loop
}
`)
	writeTestFile(t, root, "cmd/collectors/demo/plugins/demo/local.go", `package demo

func local(i *Instance) {
	i.SetLabel("local_label", "x")
}

func unreachable(i *Instance) {
	i.SetLabel("unreachable_label", "x")
}

func localCallback(i *Instance) {
	i.SetLabel("local_callback_label", "x")
}

func legacy(i *Instance) {
	i.SetLabel("legacy_label", "x")
}

func dead(i *Instance) {
	i.SetLabel("dead_label", "x")
}

func stale(i *Instance) {
	i.SetLabel("stale_label", "x")
}

func use(any) {}

func forEach(i *Instance, f func(*Instance)) {
	f(i)
}

type Cache[T any] struct{}

// Apply has the same name as the package function below and must not replace it.
func (c *Cache[T]) Apply(i *Instance) {
	i.SetLabel("generic_method_label", "x")
}

func Apply(i *Instance) {
	i.SetLabel("apply_label", "x")
}
`)
	writeTestFile(t, root, "cmd/collectors/demo/plugins/demo/demo_test.go", `package demo

func testOnly(i *Instance) {
	i.SetLabel("test_label", "x")
}
`)

	scanner := newSourceScanner(root)
	labels, err := scanner.typeLabels(collectorsModule+"/demo/plugins/demo", "Demo")
	assert.Nil(t, err)
	assert.Equal(t, labels, []string{
		"apply_label",
		"callback_label",
		"closure_label",
		"helper_label",
		"local_callback_label",
		"local_label",
		"qos_label",
		"run_label",
		"shared_label",
		"shared_value_label",
	})

	// The generic method is filed under its type, Cache, not as a package function.
	labels, err = scanner.typeLabels(collectorsModule+"/demo/plugins/demo", "Cache")
	assert.Nil(t, err)
	assert.Equal(t, labels, []string{"generic_method_label"})

	_, err = scanner.typeLabels(collectorsModule+"/demo/plugins/demo", "Missing")
	assert.NotNil(t, err)

	// A collectors package whose source cannot be read is an error, not a silent gap.
	writeTestFile(t, root, "cmd/collectors/broken/broken.go", `package broken

import "github.com/netapp/harvest/v2/cmd/collectors/gone"

type Broken struct{}

func (b *Broken) Run(i *Instance) {
	i.SetLabel("broken_label", "x")
	gone.Helper(i)
}
`)
	labels, err = scanner.typeLabels(collectorsModule+"/broken", "Broken")
	assert.NotNil(t, err)
	if err != nil {
		assert.True(t, strings.Contains(err.Error(), "gone.Helper"))
	}
	assert.Equal(t, labels, []string{"broken_label"})
}
