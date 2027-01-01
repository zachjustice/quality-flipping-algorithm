// Package end checks every statement of flip against what the Blood driver
// refuses and the reference driver lets pass, whether a test reaches it or not.
package end

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Blood accepts positional parameters only. Scripts require Exec without arguments.
func TestEveryStatementSuitsTheBloodDriver(t *testing.T) {
	found := audit(t, "../../../..", "./cmd/...", "./internal/...")
	for _, problem := range found.problems {
		t.Error(problem)
	}
	for _, call := range found.unread {
		t.Log("read this one by hand: ", call)
	}
	t.Logf("%d calls checked, %d more hold SQL or arguments that are only known when they run", found.checked, len(found.unread))
	if found.checked < 300 {
		t.Errorf("only %d calls were found", found.checked)
	}
}

// Every fault in testdata/faults is marked with what the audit must say.
func TestTheAuditFindsFaults(t *testing.T) {
	const dir = "testdata/faults"
	found := audit(t, dir, ".")
	want := map[string]string{}
	source, err := os.ReadFile(filepath.Join(dir, "faults.go"))
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(source), "\n") {
		if _, text, ok := strings.Cut(line, "// want "); ok {
			want[strconv.Itoa(i+1)] = text
		}
	}
	for _, problem := range found.problems {
		_, line, _ := strings.Cut(problem, "faults.go:")
		line, _, _ = strings.Cut(line, ":")
		if want[line] == "" || !strings.Contains(problem, want[line]) {
			t.Errorf("unexpected: %s", problem)
		}
		delete(want, line)
	}
	for line, text := range want {
		t.Errorf("line %s: missed %q", line, text)
	}
	if len(found.unread) != 3 {
		t.Errorf("to be read by hand: %q, want the last three calls", found.unread)
	}
}

type findings struct {
	problems, unread []string
	checked          int
}

func audit(t *testing.T, dir string, patterns ...string) findings {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-export", "-deps", "-json=ImportPath,Export,Dir,GoFiles,DepOnly"}, patterns...)...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	type listed struct {
		ImportPath, Export, Dir string
		GoFiles                 []string
		DepOnly                 bool
	}
	exports := map[string]string{}
	var own []listed
	for decoder := json.NewDecoder(out); ; {
		var p listed
		if err := decoder.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[p.ImportPath] = p.Export
		if !p.DepOnly {
			own = append(own, p)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	files := token.NewFileSet()
	imports := importer.ForCompiler(files, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })
	var found findings
	for _, p := range own {
		var parsed []*ast.File
		for _, name := range p.GoFiles {
			f, err := parser.ParseFile(files, filepath.Join(p.Dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			parsed = append(parsed, f)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
		config := types.Config{Importer: imports}
		if _, err := config.Check(p.ImportPath, files, parsed, info); err != nil {
			t.Fatal(err)
		}
		for _, f := range parsed {
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					found.inspect(info, files, call)
				}
				return true
			})
		}
	}
	return found
}

// inspect looks at calls that pass on SQL: whatever is named like the methods of
// database/sql and takes a string and then any number of values.
func (f *findings) inspect(info *types.Info, files *token.FileSet, call *ast.CallExpr) {
	var name *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		name = fun.Sel
	case *ast.Ident:
		name = fun
	default:
		return
	}
	method := strings.TrimSuffix(strings.ToLower(name.Name), "context")
	switch method {
	case "exec", "query", "queryrow":
	default:
		return
	}
	signature, ok := info.Types[call.Fun].Type.(*types.Signature)
	if !ok || !signature.Variadic() {
		return
	}
	at := signature.Params().Len() - 2
	place := files.Position(call.Pos()).String()
	if at < 0 || !isString(signature.Params().At(at).Type()) {
		// A prepared statement, whose SQL is somewhere else.
		if len(call.Args) > at+1 && at >= -1 {
			f.unread = append(f.unread, place+": prepared")
			f.types(info, place, call.Args[at+1:])
		}
		return
	}
	arguments := call.Args[at+1:]
	f.types(info, place, arguments)
	query, whole := text(info, call.Args[at])
	slots, statements, named := parameters(query)
	// A variable part of the SQL may hold the parameters that seem to be missing.
	if query == "" || call.Ellipsis.IsValid() || !whole && slots != len(arguments) {
		f.unread = append(f.unread, place)
		return
	}
	f.checked++
	if named {
		f.problems = append(f.problems, place+": named placeholder")
	} else if slots != len(arguments) {
		f.problems = append(f.problems, fmt.Sprintf("%s: %d parameters, %d arguments", place, slots, len(arguments)))
	}
	if statements > 1 && method != "exec" {
		f.problems = append(f.problems, place+": query of a script")
	} else if statements > 1 && len(arguments) > 0 {
		f.problems = append(f.problems, place+": arguments to a script")
	}
}

func isString(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.String
}

func (f *findings) types(info *types.Info, place string, arguments []ast.Expr) {
	for i, argument := range arguments {
		t := info.Types[argument].Type
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		switch t.String() {
		case "time.Time", "database/sql.NullTime", "database/sql.NamedArg":
			f.problems = append(f.problems, fmt.Sprintf("%s: argument %d is a %s", place, i+1, t))
		}
	}
}

var verb = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)

// text is the SQL of e, and whether that is all of it. What a variable or a verb
// of Sprintf adds is left out.
func text(info *types.Info, e ast.Expr) (sql string, whole bool) {
	e = ast.Unparen(e)
	if v := info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v), true
	}
	switch e := e.(type) {
	case *ast.BinaryExpr:
		left, wholeLeft := text(info, e.X)
		right, wholeRight := text(info, e.Y)
		return left + right, wholeLeft && wholeRight
	case *ast.CallExpr:
		if fun, ok := e.Fun.(*ast.SelectorExpr); ok && fun.Sel.Name == "Sprintf" {
			format, _ := text(info, e.Args[0])
			return verb.ReplaceAllString(format, ""), false
		}
	}
	return "", false
}

// SQLite accepts all non-ASCII bytes in identifiers and allows $ after the
// first character. Consume the whole identifier before looking for another bind.
const idChar = `[A-Za-z0-9_$\x80-\x{10ffff}]`
const identifier = `[A-Za-z_\x80-\x{10ffff}]` + idChar + `*`
const bindPrefixes = ":@$#"
const placeholder = "[" + bindPrefixes + "]" + idChar + `+`

// SQLite also ends a block comment at EOF if at least one byte follows /*.
const comment = `--[^\n\x00]*|/\*([^\x00]*?\*/|[^\x00]+$)`

// Match quoted text, comments and parameters before individual non-space characters.
var lexeme = regexp.MustCompile("(?s)'[^']*'|\"[^\"]*\"|`[^`]*`|\\[[^]]*\\]|" + comment + "|\\?[0-9]*|" + placeholder + "|" + identifier + "|\\S")

// parameters returns SQLite's highest parameter number, the statement count,
// and whether any parameter is named.
func parameters(query string) (highest, statements int, named bool) {
	names := map[string]bool{}
	inStatement := false
	for _, found := range lexeme.FindAllString(query, -1) {
		if strings.HasPrefix(found, "--") || strings.HasPrefix(found, "/*") {
			continue
		}
		if found == ";" {
			inStatement = false
			continue
		}
		if !inStatement {
			statements++
			inStatement = true
		}
		switch {
		case found == "?":
			highest++
		case found[0] == '?':
			n, _ := strconv.Atoi(found[1:])
			highest = max(highest, n)
		case len(found) > 1 && strings.ContainsRune(bindPrefixes, rune(found[0])):
			if !names[found] {
				names[found] = true
				highest++
			}
		}
	}
	return highest, statements, len(names) > 0
}
