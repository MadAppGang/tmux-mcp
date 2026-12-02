package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// backendWord matches a word an agent must never be shown: the name of a
// multiplexer the server drives, or of the shell-history tool it reads exit
// codes from. The agent works with one contract whichever of them is behind
// it.
var backendWord = regexp.MustCompile(`(?i)tmux|herdr|atuin`)

// TestToolDescriptionsNameNoBackend reads every tool description and argument
// description from tools/list, which is what the agent is shown, and fails on
// any that names a backend or the history tool.
func TestToolDescriptionsNameNoBackend(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	c := newMCPClient(t)
	raw := c.call(t, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(list.Tools) == 0 {
		t.Fatal("tools/list returned no tools")
	}
	for _, tool := range list.Tools {
		if w := backendWord.FindString(tool.Description); w != "" {
			t.Errorf("%s: the description names %q: %q", tool.Name, w, tool.Description)
		}
		for name, prop := range tool.InputSchema.Properties {
			if w := backendWord.FindString(prop.Description); w != "" {
				t.Errorf("%s.%s: the description names %q: %q", tool.Name, name, w, prop.Description)
			}
		}
	}
	if w := backendWord.FindString(channelInstructions); w != "" {
		t.Errorf("the channel-mode instructions name %q", w)
	}
}

// TestNotesAndErrorsNameNoBackend reads the package source and fails on any
// note constant, or any error text built with fmt.Errorf or errors.New, that
// names a backend or the history tool. A note constant is any constant or
// package variable whose name contains "note".
func TestNotesAndErrorsNameNoBackend(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	notes := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, name := range n.Names {
					if !strings.Contains(strings.ToLower(name.Name), "note") || i >= len(n.Values) {
						continue
					}
					text, ok := literalText(n.Values[i])
					if !ok {
						continue
					}
					notes++
					if w := backendWord.FindString(text); w != "" {
						t.Errorf("%s: note %s names %q: %q", fset.Position(name.Pos()), name.Name, w, text)
					}
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || len(n.Args) == 0 {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || !(pkg.Name == "fmt" && sel.Sel.Name == "Errorf" || pkg.Name == "errors" && sel.Sel.Name == "New") {
					return true
				}
				if text, ok := literalText(n.Args[0]); ok {
					if w := backendWord.FindString(text); w != "" {
						t.Errorf("%s: an error names %q: %q", fset.Position(n.Pos()), w, text)
					}
				}
			}
			return true
		})
	}
	if notes < 5 {
		t.Fatalf("found only %d note constants; the scan is not reading what it should", notes)
	}
}

// literalText joins the string literals of a constant expression built with +.
func literalText(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.ParenExpr:
		return literalText(e.X)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		a, ok := literalText(e.X)
		if !ok {
			return "", false
		}
		b, ok := literalText(e.Y)
		return a + b, ok
	}
	return "", false
}
