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
// information, finds every use of the config store's read methods, and works
// out which keys each read can use. A read whose key it cannot work out fails
// the test with its file and line, unless the function is in dynamicReads
// with a reason. A failure is always the safe outcome: the scan follows only
// the shapes it understands, and anything else is an error.
//
// Known limits, by design: a slice of keys handed to another function is
// taken to be unchanged by it, and SQL built at run time from non-constant
// strings is not seen. It does not check the other way either: some seed
// keys are read only by the nightly shell scripts or the admin UI.

const modulePath = "github.com/jeffdafoe/llm-memory-api/go/server"

// readMethods are the config.Store methods that read a key. The key is the
// first argument of a method call.
var readMethods = map[string]bool{"Get": true, "Lookup": true, "WholeNumber": true}

// dynamicReads are functions, as "package.Function", that read a config key
// the test cannot work out from the code, with the reason that is safe.
var dynamicReads = map[string]string{
	"privacy.fillPlaceholders": "fills the {{key}} placeholders a privacy policy names; only keys ending in _retention_days are allowed, and a key that is missing leaves the placeholder as written",
}

// sqlReads are the functions allowed to read the config table with SQL
// instead of through the store, as "package.Function", each with the one
// query it may hold, exactly as the server sends it. A changed query fails
// the test, so whoever changes it checks which keys it now reads.
var sqlReads = map[string]string{
	// Loads every row into the store.
	"config.Load": "SELECT key, value FROM config",
	// Lists every row for the dashboard.
	"admin.configList": "SELECT key, value, description FROM config ORDER BY key",
	// Reads the keys in agentConfigKeys ($1), which this test checks.
	"agent.agentConfig": "SELECT key, value FROM config WHERE key = ANY($1)",
	// `memory-api create-agents` locks a row and changes it in its own
	// transaction. The first is the seeded key hosted_realms. The second reads
	// the keys that the application's file names; one with no row is an error.
	"main.hostRealm": "SELECT value FROM config WHERE key = 'hosted_realms' FOR UPDATE",
	"main.settings":  "SELECT value FROM config WHERE key = $1 FOR UPDATE",
}

// sqlRef is one constant string that holds SQL on the config table.
type sqlRef struct {
	pos  token.Position
	text string
}

// fromConfig finds SQL that reads the config table, in any spelling of the
// table name. It is matched against constant string values, so text split
// over lines or built from constants with + is seen as the server sends it.
var fromConfig = regexp.MustCompile(`(?is)\b(?:from|join)\s+(?:"?public"?\s*\.\s*)?"?config"?(?:[^a-z0-9_]|$)`)

func TestEveryReadKeyHasASeedRow(t *testing.T) {
	if testing.Short() {
		t.Skip("loads and type-checks the whole server")
	}
	rows := map[string]Row{}
	for _, row := range readSeedRows(t) {
		rows[row.Key] = row
	}

	s := loadScanner(t, "../..", modulePath+"/internal/config") // go/server, the module root
	keys, errs := s.scan()
	agentKeys, agentErrs := s.agentConfigKeys(modulePath + "/internal/agent")
	for _, f := range agentKeys {
		if _, seen := keys[f.key]; !seen {
			keys[f.key] = f.pos
		}
	}
	errs = append(errs, agentErrs...)

	var problems []string
	usedDynamic := map[string]bool{}
	for _, e := range errs {
		if _, ok := dynamicReads[e.fn]; ok {
			usedDynamic[e.fn] = true
			continue
		}
		problems = append(problems, e.String())
	}
	problems = append(problems, checkSQL(s.sqlFns, sqlReads)...)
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

// checkSQL compares the SQL on the config table found in each function with
// the allowed query per function.
func checkSQL(found map[string][]sqlRef, allowed map[string]string) []string {
	var problems []string
	for fn, queries := range found {
		want, ok := allowed[fn]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: %s reads the config table with SQL; read keys through config.Store, or add the function and its query to sqlReads in this test", queries[0].pos, fn))
		case len(queries) > 1:
			problems = append(problems, fmt.Sprintf("%s: %s has %d queries on the config table; sqlReads allows one", queries[1].pos, fn, len(queries)))
		case queries[0].text != want:
			problems = append(problems, fmt.Sprintf("%s: %s's query on the config table changed to %q; check the keys it reads, then update sqlReads in this test", queries[0].pos, fn, queries[0].text))
		}
	}
	for fn := range allowed {
		if _, ok := found[fn]; !ok {
			problems = append(problems, fmt.Sprintf("sqlReads names %s, which no longer reads the config table; remove it", fn))
		}
	}
	return problems
}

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

// evalError is a config read, or part of one, the test cannot follow.
type evalError struct {
	pos token.Position
	fn  string
	msg string
}

func (e evalError) String() string {
	return fmt.Sprintf("%s: cannot work out the config key (%s), in %s", e.pos, e.msg, e.fn)
}

// callRef is one call of a function. offset is 1 for a method expression
// call (T.Method(receiver, args...)), where the receiver comes first.
type callRef struct {
	call   *ast.CallExpr
	pkg    *packages.Package
	fn     string
	offset int
}

type scanner struct {
	pkgs       []*packages.Package
	configPath string
	store      types.Type // *config.Store

	params      map[*types.Var]paramRef
	calls       map[types.Object][]callRef
	uses        map[types.Object]int     // every use of a function or variable
	callUses    map[types.Object]int     // the uses that are the callee of a call
	rangeValues map[*types.Var][]exprRef // every range a variable takes values from
	// assigns holds every expression assigned to a variable. A nil expr
	// means an assignment the test cannot follow (a multi-value call or an
	// operator such as +=).
	assigns map[*types.Var][]exprRef
	// mutated are variables changed through an index, a field or a pointer,
	// or whose address is taken.
	mutated map[*types.Var]token.Position

	reads    []exprRef                  // the key argument of each config read
	readSels map[*ast.SelectorExpr]bool // read-method selections that are reads
	errs     []evalError                // read methods used in a way the test cannot follow
	sqlFns   map[string][]sqlRef        // functions with SQL on the config table
	visiting map[*types.Var]bool
}

// loadScanner loads every package under dir and indexes it. configPath is
// the import path of the package that declares Store.
func loadScanner(t *testing.T, dir, configPath string) *scanner {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports,
		Dir: dir,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("the packages did not load")
	}
	s := &scanner{
		pkgs:        pkgs,
		configPath:  configPath,
		params:      map[*types.Var]paramRef{},
		calls:       map[types.Object][]callRef{},
		uses:        map[types.Object]int{},
		callUses:    map[types.Object]int{},
		rangeValues: map[*types.Var][]exprRef{},
		assigns:     map[*types.Var][]exprRef{},
		mutated:     map[*types.Var]token.Position{},
		readSels:    map[*ast.SelectorExpr]bool{},
		sqlFns:      map[string][]sqlRef{},
		visiting:    map[*types.Var]bool{},
	}
	for _, pkg := range pkgs {
		if pkg.PkgPath == configPath {
			if obj, ok := pkg.Types.Scope().Lookup("Store").(*types.TypeName); ok {
				s.store = types.NewPointer(obj.Type())
			}
		}
	}
	if s.store == nil {
		t.Fatalf("Store not found in %s", configPath)
	}
	for _, pkg := range pkgs {
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if obj := pkg.TypesInfo.Defs[d.Name]; obj != nil {
						s.addParams(pkg, obj, d.Type)
					}
					if d.Body != nil {
						s.index(pkg, pkg.Name+"."+d.Name.Name, d.Body)
					}
				case *ast.GenDecl:
					s.index(pkg, pkg.Name+".<package>", d)
				}
			}
		}
	}
	return s
}

// scan returns every key the config reads can use, and the reads it cannot
// follow.
func (s *scanner) scan() (map[string]token.Position, []evalError) {
	keys := map[string]token.Position{}
	errs := append([]evalError{}, s.errs...)
	for _, read := range s.reads {
		found, e := s.eval(read, 0)
		for _, f := range found {
			if _, seen := keys[f.key]; !seen {
				keys[f.key] = f.pos
			}
		}
		errs = append(errs, e...)
	}
	return keys, errs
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

// rootVar is the variable at the root of x, x[i], x.f, *x and (x).
func rootVar(pkg *packages.Package, e ast.Expr) *types.Var {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return varOf(pkg, x)
		case *ast.IndexExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// sliceBase is x for x[a:b], so that a re-slice counts as sharing x.
func sliceBase(e ast.Expr) ast.Expr {
	if s, ok := e.(*ast.SliceExpr); ok {
		return s.X
	}
	return e
}

// callee strips parentheses and generic instantiation from a call's
// function: (f)(x), f[T](x), x.m[T](x).
func callee(e ast.Expr) ast.Expr {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		default:
			return e
		}
	}
}

// index walks one function body (or package-level declaration) and records
// what the evaluation needs.
func (s *scanner) index(pkg *packages.Package, fn string, root ast.Node) {
	ast.Inspect(root, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok {
			if tv, ok := pkg.TypesInfo.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
				if text := constant.StringVal(tv.Value); fromConfig.MatchString(text) {
					s.sqlFns[fn] = append(s.sqlFns[fn], sqlRef{pos: pkg.Fset.Position(e.Pos()), text: text})
				}
				// A constant's parts are constants too; count it once.
				return false
			}
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			s.indexCall(pkg, fn, n)
		case *ast.SelectorExpr:
			s.indexSelector(pkg, fn, n)
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[n]; obj != nil {
				s.uses[obj]++
			}
		case *ast.RangeStmt:
			if id, ok := n.Value.(*ast.Ident); ok {
				if v := varOf(pkg, id); v != nil {
					s.rangeValues[v] = append(s.rangeValues[v], exprRef{expr: n.X, pkg: pkg, fn: fn})
				}
			}
		case *ast.AssignStmt:
			s.indexAssign(pkg, fn, n.Lhs, n.Rhs, n.Tok == token.ASSIGN || n.Tok == token.DEFINE)
		case *ast.IncDecStmt:
			s.indexAssign(pkg, fn, []ast.Expr{n.X}, nil, false)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				if v := rootVar(pkg, n.X); v != nil {
					s.mutated[v] = pkg.Fset.Position(n.Pos())
				}
			}
		case *ast.ValueSpec:
			lhs := make([]ast.Expr, len(n.Names))
			for i, name := range n.Names {
				lhs[i] = name
			}
			if len(n.Values) > 0 {
				s.indexAssign(pkg, fn, lhs, n.Values, true)
			}
		}
		return true
	})
}

func (s *scanner) indexCall(pkg *packages.Package, fn string, call *ast.CallExpr) {
	var target types.Object
	offset := 0
	switch f := callee(call.Fun).(type) {
	case *ast.Ident:
		target = pkg.TypesInfo.Uses[f]
	case *ast.SelectorExpr:
		target = pkg.TypesInfo.Uses[f.Sel]
		sel := pkg.TypesInfo.Selections[f]
		if sel != nil && sel.Kind() == types.MethodExpr {
			offset = 1
		}
		if sel != nil && s.isReadMethod(pkg, f, sel) {
			s.readSels[f] = true
			if len(call.Args) > offset {
				s.reads = append(s.reads, exprRef{expr: call.Args[offset], pkg: pkg, fn: fn})
			}
		}
	}
	if target != nil {
		s.callUses[target]++
		s.calls[target] = append(s.calls[target], callRef{call: call, pkg: pkg, fn: fn, offset: offset})
	}
}

// indexSelector catches a read method used other than as the function of a
// call: a method value (get := store.Get) or a method expression passed
// along. The test cannot follow those.
func (s *scanner) indexSelector(pkg *packages.Package, fn string, e *ast.SelectorExpr) {
	if s.readSels[e] {
		return
	}
	sel := pkg.TypesInfo.Selections[e]
	if sel != nil && s.isReadMethod(pkg, e, sel) {
		s.errs = append(s.errs, evalError{pos: pkg.Fset.Position(e.Pos()), fn: fn, msg: "the store's " + e.Sel.Name + " is used as a value; call it directly"})
	}
}

// isReadMethod reports whether a selection is one of the store's read
// methods: declared on config.Store (also when promoted through an embedded
// field), or an interface method the store satisfies (such as dream.Config).
func (s *scanner) isReadMethod(pkg *packages.Package, e *ast.SelectorExpr, sel *types.Selection) bool {
	if !readMethods[e.Sel.Name] || pkg.PkgPath == s.configPath {
		return false
	}
	if sel.Kind() != types.MethodVal && sel.Kind() != types.MethodExpr {
		return false
	}
	method, ok := sel.Obj().(*types.Func)
	if !ok {
		return false
	}
	recv := method.Type().(*types.Signature).Recv()
	if recv == nil {
		return false
	}
	recvType := recv.Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	if named, ok := recvType.(*types.Named); ok && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == s.configPath && named.Obj().Name() == "Store" {
		return true
	}
	iface, ok := recvType.Underlying().(*types.Interface)
	return ok && iface.NumMethods() > 0 && types.Implements(s.store, iface)
}

func (s *scanner) indexAssign(pkg *packages.Package, fn string, lhs, rhs []ast.Expr, plain bool) {
	// alias := keys shares keys' backing array (or map, or pointee): a
	// write through alias changes keys, so keys counts as changed.
	for _, r := range rhs {
		t := pkg.TypesInfo.TypeOf(r)
		if t == nil {
			continue
		}
		switch t.Underlying().(type) {
		case *types.Slice, *types.Map, *types.Pointer:
			if v := rootVar(pkg, sliceBase(r)); v != nil {
				s.mutated[v] = pkg.Fset.Position(r.Pos())
			}
		}
	}
	for i, l := range lhs {
		id, ok := l.(*ast.Ident)
		if !ok {
			// keys[0] = ..., x.key = ..., *p = ...: the root variable's
			// value is no longer what it was set to.
			if v := rootVar(pkg, l); v != nil {
				s.mutated[v] = pkg.Fset.Position(l.Pos())
			}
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

func failAt(ref exprRef, format string, args ...any) ([]found, []evalError) {
	return nil, []evalError{{pos: ref.pkg.Fset.Position(ref.expr.Pos()), fn: ref.fn, msg: fmt.Sprintf(format, args...)}}
}

// eval returns every key ref can stand for, and the parts it cannot work out.
func (s *scanner) eval(ref exprRef, depth int) ([]found, []evalError) {
	if depth > maxDepth {
		return failAt(ref, "the key passes through more than %d functions", maxDepth)
	}
	if tv, ok := ref.pkg.TypesInfo.Types[ref.expr]; ok && tv.Value != nil {
		if tv.Value.Kind() != constant.String {
			return failAt(ref, "the key is a constant that is not a string")
		}
		return []found{{key: constant.StringVal(tv.Value), pos: ref.pkg.Fset.Position(ref.expr.Pos())}}, nil
	}
	switch e := ref.expr.(type) {
	case *ast.ParenExpr:
		return s.eval(exprRef{expr: e.X, pkg: ref.pkg, fn: ref.fn}, depth)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return failAt(ref, "operator %s", e.Op)
		}
		left, leftErrs := s.eval(exprRef{expr: e.X, pkg: ref.pkg, fn: ref.fn}, depth)
		right, rightErrs := s.eval(exprRef{expr: e.Y, pkg: ref.pkg, fn: ref.fn}, depth)
		var out []found
		for _, l := range left {
			for _, r := range right {
				out = append(out, found{key: l.key + r.key, pos: ref.pkg.Fset.Position(ref.expr.Pos())})
			}
		}
		return out, append(leftErrs, rightErrs...)
	case *ast.Ident:
		v, ok := ref.pkg.TypesInfo.Uses[e].(*types.Var)
		if !ok {
			return failAt(ref, "%s is not a variable", e.Name)
		}
		return s.evalVar(v, ref, depth)
	case *ast.SelectorExpr:
		return s.evalField(e, ref, depth)
	}
	return failAt(ref, "unsupported expression %T", ref.expr)
}

// evalVar returns every value a variable can hold: the arguments its
// function is called with when it is a parameter, the elements when it is a
// range value, and everything assigned to it.
func (s *scanner) evalVar(v *types.Var, ref exprRef, depth int) ([]found, []evalError) {
	if s.visiting[v] {
		return failAt(ref, "%s depends on itself", v.Name())
	}
	if pos, ok := s.mutated[v]; ok {
		return failAt(ref, "%s is changed or shared at %s", v.Name(), pos)
	}
	s.visiting[v] = true
	defer delete(s.visiting, v)

	var out []found
	var errs []evalError
	collect := func(f []found, e []evalError) {
		out = append(out, f...)
		errs = append(errs, e...)
	}
	p, isParam := s.params[v]
	ranges := s.rangeValues[v]
	assigned := s.assigns[v]
	if !isParam && len(ranges) == 0 && len(assigned) == 0 {
		return failAt(ref, "%s has no value the test can see", v.Name())
	}
	if isParam {
		calls := s.calls[p.fn]
		switch {
		case len(calls) == 0:
			collect(failAt(ref, "%s is a parameter of %s, which is never called", v.Name(), p.fn.Name()))
		case s.uses[p.fn] != s.callUses[p.fn]:
			// f used as a value (alias := f; passed as a callback) is a
			// call the test cannot see.
			collect(failAt(ref, "%s is a parameter of %s, which is used other than in a direct call", v.Name(), p.fn.Name()))
		}
		for _, c := range calls {
			index := p.index + c.offset
			if index >= len(c.call.Args) {
				collect(nil, []evalError{{pos: c.pkg.Fset.Position(c.call.Pos()), fn: c.fn, msg: "call has too few arguments"}})
				continue
			}
			collect(s.eval(exprRef{expr: c.call.Args[index], pkg: c.pkg, fn: c.fn}, depth+1))
		}
	}
	// for _, k = range ... can give one variable several ranges.
	for _, r := range ranges {
		elements, why := s.elements(r)
		if why != "" {
			collect(failAt(ref, "%s ranges over %s", v.Name(), why))
		}
		for _, el := range elements {
			collect(s.eval(el, depth))
		}
	}
	for _, a := range assigned {
		if a.expr == nil {
			collect(failAt(ref, "%s is set in a way the test cannot follow", v.Name()))
			continue
		}
		if _, isFunc := a.expr.(*ast.FuncLit); isFunc {
			continue
		}
		collect(s.eval(a, depth))
	}
	return out, errs
}

// evalField handles x.field where x ranges over a composite literal of
// structs: the field's value in each element.
func (s *scanner) evalField(e *ast.SelectorExpr, ref exprRef, depth int) ([]found, []evalError) {
	id, ok := e.X.(*ast.Ident)
	if !ok {
		return failAt(ref, "field of an expression")
	}
	v, ok := ref.pkg.TypesInfo.Uses[id].(*types.Var)
	if !ok {
		return failAt(ref, "%s.%s is not a field of a variable", id.Name, e.Sel.Name)
	}
	if len(s.rangeValues[v]) != 1 || len(s.assigns[v]) > 0 {
		return failAt(ref, "%s is not only the value of one range", id.Name)
	}
	r := s.rangeValues[v][0]
	if pos, changed := s.mutated[v]; changed {
		return failAt(ref, "%s is changed at %s", id.Name, pos)
	}
	elements, why := s.elements(r)
	if why != "" {
		return failAt(ref, "%s ranges over %s", id.Name, why)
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
			errs = append(errs, evalError{pos: el.pkg.Fset.Position(lit.Pos()), fn: el.fn, msg: "element does not set field " + e.Sel.Name})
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
// composite literal, or a variable set exactly once, from a composite
// literal, and never changed after. The string is why it cannot tell, or "".
func (s *scanner) elements(r exprRef) ([]exprRef, string) {
	lit, ok := r.expr.(*ast.CompositeLit)
	if !ok {
		id, isIdent := r.expr.(*ast.Ident)
		if !isIdent {
			return nil, "an expression that is not a literal"
		}
		v, isVar := r.pkg.TypesInfo.Uses[id].(*types.Var)
		if !isVar {
			return nil, id.Name + ", which is not a variable"
		}
		var why string
		r, why = s.literalOf(v)
		if why != "" {
			return nil, why
		}
		lit = r.expr.(*ast.CompositeLit)
	}
	switch t := r.pkg.TypesInfo.TypeOf(lit).Underlying().(type) {
	case *types.Map:
		return nil, "a map"
	case *types.Array:
		// [3]string{"a"} also holds two empty strings.
		if t.Len() != int64(len(lit.Elts)) {
			return nil, "an array with elements left unset"
		}
	}
	out := make([]exprRef, 0, len(lit.Elts))
	for _, el := range lit.Elts {
		if _, keyed := el.(*ast.KeyValueExpr); keyed {
			return nil, "a literal with indexed elements"
		}
		out = append(out, exprRef{expr: el, pkg: r.pkg, fn: r.fn})
	}
	return out, ""
}

// literalOf is the composite literal a variable is set to, when it is set
// exactly once, from a literal, and never changed after.
func (s *scanner) literalOf(v *types.Var) (exprRef, string) {
	if len(s.assigns[v]) != 1 || s.assigns[v][0].expr == nil {
		return exprRef{}, v.Name() + ", which is not set once from a literal"
	}
	if pos, changed := s.mutated[v]; changed {
		return exprRef{}, fmt.Sprintf("%s, which is changed at %s", v.Name(), pos)
	}
	r := s.assigns[v][0]
	if _, ok := r.expr.(*ast.CompositeLit); !ok {
		return exprRef{}, v.Name() + ", which is not set from a literal"
	}
	return r, ""
}

// agentConfigKeys are the keys agent.agentConfig reads with SQL: the
// package-level agentConfigKeys literal in pkgPath.
func (s *scanner) agentConfigKeys(pkgPath string) ([]found, []evalError) {
	for _, pkg := range s.pkgs {
		if pkg.PkgPath != pkgPath {
			continue
		}
		v, ok := pkg.Types.Scope().Lookup("agentConfigKeys").(*types.Var)
		if !ok {
			break
		}
		lit, why := s.literalOf(v)
		var elements []exprRef
		if why == "" {
			elements, why = s.elements(lit)
		}
		if why != "" {
			return nil, []evalError{{fn: "agent.<package>", msg: "agentConfigKeys: " + why}}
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
