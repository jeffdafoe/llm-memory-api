package configdocs

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// This file checks that every config key the server reads has a row in
// seed.sql with a description. It loads the server's Go code with type
// information, finds every call that reads a key from the config store, and
// works out which keys each call can read. A call whose key it cannot work
// out fails the test, naming the file and line, unless the function is in
// dynamicReads with a reason.
//
// It does not check the other way. Some seed keys are read only by the
// nightly shell scripts or the admin UI, not by Go.

const (
	modulePath    = "github.com/jeffdafoe/llm-memory-api/go/server"
	configPkgPath = modulePath + "/internal/config"
)

// readMethods are the config.Store methods that read a key. The key is
// always the first argument.
var readMethods = map[string]bool{"Get": true, "Lookup": true, "WholeNumber": true}

// dynamicReads are functions, as "package.Function", that read a config key
// the test cannot work out from the code, with the reason that is safe.
var dynamicReads = map[string]string{
	"privacy.fillPlaceholders": "fills the {{key}} placeholders a privacy policy names; only keys ending in _retention_days are allowed, and a key that is missing leaves the placeholder as written",
}

// sqlReads are the functions allowed to read the config table with SQL
// instead of through the store, as "package.Function".
var sqlReads = map[string]string{
	"config.Load":       "loads every row into the store",
	"admin.configList":  "lists every row for the dashboard",
	"agent.agentConfig": "reads the keys in agentConfigKeys, which this test checks",
}

// fromConfig finds SQL that reads the config table.
var fromConfig = regexp.MustCompile(`(?i)\bfrom\s+config\b`)

// exprRef is an expression with the package and the function it is in.
type exprRef struct {
	expr ast.Expr
	pkg  *packages.Package
	fn   string
}

// paramRef says a variable is parameter index of fn. fn is a *types.Func,
// or the *types.Var a function literal is assigned to.
type paramRef struct {
	fn    types.Object
	index int
}

// found is one key a read can use, with where its text comes from.
type found struct {
	key string
	pos token.Position
}

// evalError is a key expression the test could not work out.
type evalError struct {
	pos token.Position
	fn  string
	msg string
}

type scanner struct {
	store types.Type // *config.Store

	params      map[*types.Var]paramRef
	calls       map[types.Object][]*callRef
	rangeValues map[*types.Var]exprRef
	// assigns holds every expression assigned to a variable. A nil expr
	// means an assignment the test cannot follow (a multi-value call or an
	// operator such as +=).
	assigns  map[*types.Var][]exprRef
	reads    []exprRef // the key argument of each config read
	sqlFns   map[string]token.Position
	visiting map[*types.Var]bool
}

type callRef struct {
	call *ast.CallExpr
	pkg  *packages.Package
	fn   string
}

func TestEveryReadKeyHasASeedRow(t *testing.T) {
	if testing.Short() {
		t.Skip("loads and type-checks the whole server")
	}
	rows := map[string]Row{}
	for _, row := range readSeedRows(t) {
		rows[row.Key] = row
	}

	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports,
		Dir: "../..", // go/server, the module root
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("the server's packages did not load")
	}

	s := newScanner(t, pkgs)
	var problems []string
	keys := map[string]token.Position{}
	usedDynamic := map[string]bool{}

	addResults := func(results []found, errs []evalError) {
		for _, f := range results {
			if _, seen := keys[f.key]; !seen {
				keys[f.key] = f.pos
			}
		}
		for _, e := range errs {
			if _, ok := dynamicReads[e.fn]; ok {
				usedDynamic[e.fn] = true
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: cannot work out the config key (%s), in %s", e.pos, e.msg, e.fn))
		}
	}
	for _, read := range s.reads {
		addResults(s.eval(read, 0))
	}
	addResults(s.agentConfigKeys(pkgs))

	for fn, pos := range s.sqlFns {
		if _, ok := sqlReads[fn]; !ok {
			problems = append(problems, fmt.Sprintf("%s: %s reads the config table with SQL; read keys through config.Store, or add the function to sqlReads in this test", pos, fn))
		}
	}
	for fn := range sqlReads {
		if _, ok := s.sqlFns[fn]; !ok {
			problems = append(problems, fmt.Sprintf("sqlReads names %s, which no longer reads the config table; remove it", fn))
		}
	}
	for fn := range dynamicReads {
		if !usedDynamic[fn] {
			problems = append(problems, fmt.Sprintf("dynamicReads names %s, which has no config read the test cannot work out; remove it", fn))
		}
	}

	for key, pos := range keys {
		row, ok := rows[key]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: config key %q has no row in migrations/seed.sql. Add the row there and a migration that inserts it.", pos, key))
		case strings.TrimSpace(row.Description) == "":
			problems = append(problems, fmt.Sprintf("%s: config key %q has no description in migrations/seed.sql", pos, key))
		}
	}

	// A count far below the number of seed rows would mean the scan stopped
	// finding reads, which would make the test pass for the wrong reason.
	if len(keys) < len(rows)/2 {
		problems = append(problems, fmt.Sprintf("found only %d config keys read in Go code, against %d seed rows; the scan has stopped finding reads", len(keys), len(rows)))
	}

	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
	t.Logf("checked %d config keys read in Go code", len(keys))
}

func newScanner(t *testing.T, pkgs []*packages.Package) *scanner {
	s := &scanner{
		params:      map[*types.Var]paramRef{},
		calls:       map[types.Object][]*callRef{},
		rangeValues: map[*types.Var]exprRef{},
		assigns:     map[*types.Var][]exprRef{},
		sqlFns:      map[string]token.Position{},
		visiting:    map[*types.Var]bool{},
	}
	for _, pkg := range pkgs {
		if pkg.PkgPath == configPkgPath {
			if obj, ok := pkg.Types.Scope().Lookup("Store").(*types.TypeName); ok {
				s.store = types.NewPointer(obj.Type())
			}
		}
	}
	if s.store == nil {
		t.Fatal("config.Store not found")
	}
	for _, pkg := range pkgs {
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					fn := pkg.Name + "." + d.Name.Name
					if obj := pkg.TypesInfo.Defs[d.Name]; obj != nil {
						s.addParams(pkg, obj, d.Type)
					}
					if d.Body != nil {
						s.index(pkg, fn, d.Body)
					}
				case *ast.GenDecl:
					s.index(pkg, pkg.Name+".<package>", d)
				}
			}
		}
	}
	return s
}

// addParams records the parameters of a function as its own.
func (s *scanner) addParams(pkg *packages.Package, fn types.Object, ft *ast.FuncType) {
	index := 0
	for _, field := range ft.Params.List {
		for _, name := range field.Names {
			if v, ok := pkg.TypesInfo.Defs[name].(*types.Var); ok {
				s.params[v] = paramRef{fn: fn, index: index}
			}
			index++
		}
		if len(field.Names) == 0 {
			index++
		}
	}
}

// varOf is the variable an identifier defines or uses.
func varOf(pkg *packages.Package, id *ast.Ident) *types.Var {
	if v, ok := pkg.TypesInfo.Defs[id].(*types.Var); ok {
		return v
	}
	v, _ := pkg.TypesInfo.Uses[id].(*types.Var)
	return v
}

// index walks one function body (or package-level declaration) and records
// what the evaluation needs: calls, parameters of named function literals,
// range variables, assignments, config reads and SQL that reads config.
func (s *scanner) index(pkg *packages.Package, fn string, root ast.Node) {
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			s.indexCall(pkg, fn, n)
		case *ast.RangeStmt:
			if id, ok := n.Value.(*ast.Ident); ok {
				if v := varOf(pkg, id); v != nil {
					s.rangeValues[v] = exprRef{expr: n.X, pkg: pkg, fn: fn}
				}
			}
		case *ast.AssignStmt:
			s.indexAssign(pkg, fn, n.Lhs, n.Rhs, n.Tok == token.ASSIGN || n.Tok == token.DEFINE)
		case *ast.ValueSpec:
			lhs := make([]ast.Expr, len(n.Names))
			for i, name := range n.Names {
				lhs[i] = name
			}
			if len(n.Values) > 0 {
				s.indexAssign(pkg, fn, lhs, n.Values, true)
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && fromConfig.MatchString(n.Value) {
				if _, seen := s.sqlFns[fn]; !seen {
					s.sqlFns[fn] = pkg.Fset.Position(n.Pos())
				}
			}
		}
		return true
	})
}

func (s *scanner) indexCall(pkg *packages.Package, fn string, call *ast.CallExpr) {
	var callee types.Object
	switch f := call.Fun.(type) {
	case *ast.Ident:
		callee = pkg.TypesInfo.Uses[f]
	case *ast.SelectorExpr:
		callee = pkg.TypesInfo.Uses[f.Sel]
		if readMethods[f.Sel.Name] && pkg.PkgPath != configPkgPath && len(call.Args) > 0 {
			if sel := pkg.TypesInfo.Selections[f]; sel != nil && sel.Kind() == types.MethodVal && s.isStore(sel.Recv()) {
				s.reads = append(s.reads, exprRef{expr: call.Args[0], pkg: pkg, fn: fn})
			}
		}
	}
	if callee != nil {
		s.calls[callee] = append(s.calls[callee], &callRef{call: call, pkg: pkg, fn: fn})
	}
}

// isStore reports whether a method receiver is the config store: the
// *config.Store itself, or an interface it satisfies (such as dream.Config).
func (s *scanner) isStore(recv types.Type) bool {
	if types.Identical(recv, s.store) {
		return true
	}
	iface, ok := recv.Underlying().(*types.Interface)
	return ok && iface.NumMethods() > 0 && types.Implements(s.store, iface)
}

func (s *scanner) indexAssign(pkg *packages.Package, fn string, lhs, rhs []ast.Expr, plain bool) {
	for i, l := range lhs {
		id, ok := l.(*ast.Ident)
		if !ok {
			continue
		}
		v := varOf(pkg, id)
		if v == nil {
			continue
		}
		if !plain || len(lhs) != len(rhs) {
			s.assigns[v] = append(s.assigns[v], exprRef{pkg: pkg, fn: fn})
			continue
		}
		s.assigns[v] = append(s.assigns[v], exprRef{expr: rhs[i], pkg: pkg, fn: fn})
		// num := func(key string, ...) { ... }: calls to num pass its
		// parameters.
		if lit, ok := rhs[i].(*ast.FuncLit); ok {
			s.addParams(pkg, v, lit.Type)
		}
	}
}

// maxDepth bounds how many functions a key may pass through.
const maxDepth = 12

// eval returns every key ref can stand for, and the parts it cannot work out.
func (s *scanner) eval(ref exprRef, depth int) ([]found, []evalError) {
	pos := ref.pkg.Fset.Position(ref.expr.Pos())
	fail := func(format string, args ...any) ([]found, []evalError) {
		return nil, []evalError{{pos: pos, fn: ref.fn, msg: fmt.Sprintf(format, args...)}}
	}
	if depth > maxDepth {
		return fail("the key passes through more than %d functions", maxDepth)
	}
	if tv, ok := ref.pkg.TypesInfo.Types[ref.expr]; ok && tv.Value != nil {
		if tv.Value.Kind() != constant.String {
			return fail("the key is a constant that is not a string")
		}
		return []found{{key: constant.StringVal(tv.Value), pos: pos}}, nil
	}
	switch e := ref.expr.(type) {
	case *ast.ParenExpr:
		return s.eval(exprRef{expr: e.X, pkg: ref.pkg, fn: ref.fn}, depth)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return fail("operator %s", e.Op)
		}
		left, leftErrs := s.eval(exprRef{expr: e.X, pkg: ref.pkg, fn: ref.fn}, depth)
		right, rightErrs := s.eval(exprRef{expr: e.Y, pkg: ref.pkg, fn: ref.fn}, depth)
		var out []found
		for _, l := range left {
			for _, r := range right {
				out = append(out, found{key: l.key + r.key, pos: pos})
			}
		}
		return out, append(leftErrs, rightErrs...)
	case *ast.Ident:
		v, ok := ref.pkg.TypesInfo.Uses[e].(*types.Var)
		if !ok {
			return fail("%s is not a variable", e.Name)
		}
		return s.evalVar(v, ref, depth)
	case *ast.SelectorExpr:
		return s.evalField(e, ref, depth)
	}
	return fail("unsupported expression %T", ref.expr)
}

// evalVar returns every value a variable can hold: the arguments its
// function is called with when it is a parameter, the elements when it is a
// range value, or what is assigned to it.
func (s *scanner) evalVar(v *types.Var, ref exprRef, depth int) ([]found, []evalError) {
	pos := ref.pkg.Fset.Position(ref.expr.Pos())
	fail := func(format string, args ...any) ([]found, []evalError) {
		return nil, []evalError{{pos: pos, fn: ref.fn, msg: fmt.Sprintf(format, args...)}}
	}
	if s.visiting[v] {
		return fail("%s depends on itself", v.Name())
	}
	s.visiting[v] = true
	defer delete(s.visiting, v)

	var out []found
	var errs []evalError
	collect := func(f []found, e []evalError) {
		out = append(out, f...)
		errs = append(errs, e...)
	}
	if p, ok := s.params[v]; ok {
		calls := s.calls[p.fn]
		if len(calls) == 0 {
			return fail("%s is a parameter of %s, which is never called", v.Name(), p.fn.Name())
		}
		for _, c := range calls {
			if p.index >= len(c.call.Args) {
				collect(nil, []evalError{{pos: c.pkg.Fset.Position(c.call.Pos()), fn: c.fn, msg: "call has too few arguments"}})
				continue
			}
			collect(s.eval(exprRef{expr: c.call.Args[p.index], pkg: c.pkg, fn: c.fn}, depth+1))
		}
		return out, errs
	}
	if r, ok := s.rangeValues[v]; ok {
		elements, err := s.elements(r)
		if err != "" {
			return fail("%s ranges over %s", v.Name(), err)
		}
		for _, el := range elements {
			collect(s.eval(el, depth))
		}
		return out, errs
	}
	if as, ok := s.assigns[v]; ok {
		for _, a := range as {
			if a.expr == nil {
				collect(nil, []evalError{{pos: pos, fn: ref.fn, msg: v.Name() + " is set in a way the test cannot follow"}})
				continue
			}
			collect(s.eval(a, depth))
		}
		return out, errs
	}
	return fail("%s has no value the test can see", v.Name())
}

// evalField handles x.field where x ranges over a composite literal of
// structs: the field's value in each element.
func (s *scanner) evalField(e *ast.SelectorExpr, ref exprRef, depth int) ([]found, []evalError) {
	pos := ref.pkg.Fset.Position(e.Pos())
	fail := func(format string, args ...any) ([]found, []evalError) {
		return nil, []evalError{{pos: pos, fn: ref.fn, msg: fmt.Sprintf(format, args...)}}
	}
	id, ok := e.X.(*ast.Ident)
	if !ok {
		return fail("field of an expression")
	}
	v, ok := ref.pkg.TypesInfo.Uses[id].(*types.Var)
	if !ok {
		return fail("%s.%s is not a field of a variable", id.Name, e.Sel.Name)
	}
	r, ok := s.rangeValues[v]
	if !ok {
		return fail("%s is not a range value", id.Name)
	}
	elements, err := s.elements(r)
	if err != "" {
		return fail("%s ranges over %s", id.Name, err)
	}
	var out []found
	var errs []evalError
	for _, el := range elements {
		lit, ok := el.expr.(*ast.CompositeLit)
		if !ok {
			errs = append(errs, evalError{pos: el.pkg.Fset.Position(el.expr.Pos()), fn: el.fn, msg: "element is not a struct literal"})
			continue
		}
		value := fieldValue(el.pkg, lit, e.Sel.Name)
		if value == nil {
			errs = append(errs, evalError{pos: el.pkg.Fset.Position(lit.Pos()), fn: el.fn, msg: "element has no field " + e.Sel.Name})
			continue
		}
		f, fe := s.eval(exprRef{expr: value, pkg: el.pkg, fn: el.fn}, depth)
		out = append(out, f...)
		errs = append(errs, fe...)
	}
	return out, errs
}

// fieldValue is the value of a named field in a struct literal, keyed or
// positional.
func fieldValue(pkg *packages.Package, lit *ast.CompositeLit, name string) ast.Expr {
	st, ok := pkg.TypesInfo.TypeOf(lit).Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	for i, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == name {
				return kv.Value
			}
			continue
		}
		if i < st.NumFields() && st.Field(i).Name() == name {
			return el
		}
	}
	return nil
}

// elements are the elements of the slice or array a range ranges over: a
// composite literal, or a variable assigned exactly one composite literal.
// The string is why it cannot tell, or "".
func (s *scanner) elements(r exprRef) ([]exprRef, string) {
	lit, ok := r.expr.(*ast.CompositeLit)
	if !ok {
		id, isIdent := r.expr.(*ast.Ident)
		if !isIdent {
			return nil, "an expression that is not a literal"
		}
		v, isVar := r.pkg.TypesInfo.Uses[id].(*types.Var)
		if !isVar || len(s.assigns[v]) != 1 || s.assigns[v][0].expr == nil {
			return nil, id.Name + ", which is not set once from a literal"
		}
		r = s.assigns[v][0]
		lit, ok = r.expr.(*ast.CompositeLit)
		if !ok {
			return nil, id.Name + ", which is not set from a literal"
		}
	}
	if _, isMap := r.pkg.TypesInfo.TypeOf(lit).Underlying().(*types.Map); isMap {
		return nil, "a map"
	}
	out := make([]exprRef, 0, len(lit.Elts))
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			el = kv.Value
		}
		out = append(out, exprRef{expr: el, pkg: r.pkg, fn: r.fn})
	}
	return out, ""
}

// agentConfigKeys are the keys agent.agentConfig reads with SQL.
func (s *scanner) agentConfigKeys(pkgs []*packages.Package) ([]found, []evalError) {
	for _, pkg := range pkgs {
		if pkg.PkgPath != modulePath+"/internal/agent" {
			continue
		}
		v, ok := pkg.Types.Scope().Lookup("agentConfigKeys").(*types.Var)
		if !ok || len(s.assigns[v]) != 1 || s.assigns[v][0].expr == nil {
			break
		}
		elements, err := s.elements(s.assigns[v][0])
		if err != "" {
			return nil, []evalError{{fn: "agent.<package>", msg: "agentConfigKeys: " + err}}
		}
		var out []found
		var errs []evalError
		for _, el := range elements {
			f, e := s.eval(el, 0)
			out = append(out, f...)
			errs = append(errs, e...)
		}
		return out, errs
	}
	return nil, []evalError{{fn: "agent.<package>", msg: "agent.agentConfigKeys not found; update this test to the code that reads config with SQL"}}
}
