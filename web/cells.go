package main

// Turning notebook cells into Go source.
//
// A cell can mix declarations (func, type, var, const, import) with plain
// statements, like a Jupyter cell:
//
//	type App struct{ Test string }      <- declaration: shared by every cell
//	AppInstance.Test = "hi"             <- statement: runs when you press Run
//	AppInstance.Test                    <- last line is a value: it gets printed
//
// Statements are wrapped in a hidden "func __run_N() { ... }", which the
// generator (main.go) puts into FuncMap like any other function, so run.go can
// call it. Blank lines keep every line on its original line number.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"regexp"
	"sort"
	"strings"
)

// Standard packages that are imported automatically when a cell uses them.
var autoImports = map[string]string{
	"fmt": "fmt", "strings": "strings", "strconv": "strconv", "math": "math",
	"time": "time", "os": "os", "sort": "sort", "errors": "errors",
	"rand": "math/rand", "slices": "slices", "maps": "maps", "unicode": "unicode",
	"bytes": "bytes", "json": "encoding/json", "regexp": "regexp", "bufio": "bufio",
}

var (
	declStart = regexp.MustCompile(`^(func|type|var|const|import|package)\b`)
	shortVar  = regexp.MustCompile(`^\s*(\w+(?:\s*,\s*\w+)*)\s*:=`)
)

// scan gives, for every line, the bracket depth at the start of the line and
// the line with strings and comments blanked out (so "fmt." in a comment or a
// "{" in a string doesn't count).
func scan(lines []string) (depth []int, stripped []string) {
	d := 0
	inBlock, inRaw := false, false
	for _, ln := range lines {
		depth = append(depth, d)
		var sb strings.Builder
		for i := 0; i < len(ln); i++ {
			ch := ln[i]
			if inBlock {
				if ch == '*' && i+1 < len(ln) && ln[i+1] == '/' {
					inBlock = false
					i++
				}
				sb.WriteByte(' ')
				continue
			}
			if inRaw {
				if ch == '`' {
					inRaw = false
				}
				sb.WriteByte(' ')
				continue
			}
			switch {
			case ch == '/' && i+1 < len(ln) && ln[i+1] == '/':
				i = len(ln)
				continue
			case ch == '/' && i+1 < len(ln) && ln[i+1] == '*':
				inBlock = true
				i++
				sb.WriteString("  ")
				continue
			case ch == '`':
				inRaw = true
				sb.WriteByte(' ')
				continue
			case ch == '"' || ch == '\'':
				sb.WriteByte(ch)
				for i++; i < len(ln) && ln[i] != ch; i++ {
					if ln[i] == '\\' {
						i++
					}
					sb.WriteByte(' ')
				}
				sb.WriteByte(ch)
				continue
			case ch == '{' || ch == '(' || ch == '[':
				d++
			case ch == '}' || ch == ')' || ch == ']':
				d--
			}
			sb.WriteByte(ch)
		}
		stripped = append(stripped, sb.String())
	}
	return depth, stripped
}

// cellParts is one cell split into its declarations and its statements.
type cellParts struct {
	decls      string // declarations, statements blanked out
	stmts      string // statements, declarations blanked out
	hasStmts   bool
	usedVars   []string // "x" from "x := ..." (so Go doesn't complain they're unused)
	needsPrint bool     // last line was turned into __fmt.Println(...)
	stripped   string   // code without strings/comments, to look for package use
}

func splitCell(code string) cellParts {
	lines := strings.Split(code, "\n")
	depth, stripped := scan(lines)
	kind := make([]byte, len(lines)) // 'd' declaration, 's' statement, 0 blank

	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || depth[i] != 0 {
			continue
		}
		k := byte('s')
		if declStart.MatchString(t) || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") {
			k = 'd'
		}
		kind[i] = k
		for i+1 < len(lines) && depth[i+1] > 0 { // the rest of a { ... } or ( ... )
			i++
			kind[i] = k
		}
	}

	p := cellParts{stripped: strings.Join(stripped, "\n")}
	decl := make([]string, len(lines))
	stmt := make([]string, len(lines))
	lastStmt := -1
	for i, ln := range lines {
		if kind[i] == 's' {
			stmt[i] = ln
			p.hasStmts = true
			lastStmt = i
			if depth[i] == 0 {
				if m := shortVar.FindStringSubmatch(ln); m != nil {
					for _, v := range strings.Split(m[1], ",") {
						if v = strings.TrimSpace(v); v != "_" {
							p.usedVars = append(p.usedVars, v)
						}
					}
				}
			}
		} else {
			decl[i] = ln
		}
	}

	// Jupyter-style: if the last statement is a single-line value (not a call,
	// which might return nothing), print it.
	if lastStmt >= 0 && depth[lastStmt] == 0 && (lastStmt+1 == len(lines) || depth[lastStmt+1] == 0) {
		t := strings.TrimSpace(lines[lastStmt])
		if e, err := parser.ParseExpr(t); err == nil {
			if _, isCall := e.(*ast.CallExpr); !isCall {
				indent := lines[lastStmt][:len(lines[lastStmt])-len(strings.TrimLeft(lines[lastStmt], " \t"))]
				stmt[lastStmt] = indent + "__fmt.Println(" + t + ")"
				p.needsPrint = true
			}
		}
	}

	p.decls = strings.Join(decl, "\n")
	p.stmts = strings.Join(stmt, "\n")
	return p
}

// buildGroup turns cells that share one file (joined cells, or a single cell)
// into Go source. runs maps cell index -> name of its hidden statement function.
func buildGroup(cells []Cell, group []int, runs map[int]string) string {
	var imports []string
	seen := map[string]bool{}
	addImport := func(spec string) {
		if !seen[spec] {
			seen[spec] = true
			imports = append(imports, spec)
		}
	}

	var body strings.Builder
	var allStripped strings.Builder
	needsPrint := false
	for _, idx := range group {
		code, imps := splitImports(cells[idx].Code)
		for _, im := range imps {
			addImport(im)
		}
		p := splitCell(code)
		allStripped.WriteString(p.stripped + "\n")
		// //line keeps error/panic line numbers equal to the cell's own lines
		fmt.Fprintf(&body, "\n//line cell_%d.go:1\n%s\n", idx+1, p.decls)
		if p.hasStmts {
			fn := fmt.Sprintf("__run_%d", idx+1)
			runs[idx] = fn
			fmt.Fprintf(&body, "\nfunc %s() {\n//line cell_%d.go:1\n%s\n", fn, idx+1, p.stmts)
			for _, v := range p.usedVars {
				fmt.Fprintf(&body, "\t_ = %s\n", v)
			}
			body.WriteString("}\n")
			needsPrint = needsPrint || p.needsPrint
		}
	}

	// Automatic imports for packages the code uses but didn't import.
	used := allStripped.String()
	names := make([]string, 0, len(autoImports))
	for n := range autoImports {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		path := `"` + autoImports[name] + `"`
		already := false
		for _, im := range imports {
			if strings.HasSuffix(im, path) {
				already = true
			}
		}
		if !already && regexp.MustCompile(`(?:^|[^.\w])`+name+`\.`).MatchString(used) {
			addImport(path)
		}
	}
	if needsPrint {
		addImport(`__fmt "fmt"`)
	}

	src := "package main\n"
	if len(imports) > 0 {
		src += "import (\n\t" + strings.Join(imports, "\n\t") + "\n)\n"
	}
	return src + body.String()
}
