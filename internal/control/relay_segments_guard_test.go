package control

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// relaySegmentsActiveOnly is the annotation a loop over the running topology
// alone must carry, with its reason, on the line above or the same line.
var relaySegmentsActiveOnly = regexp.MustCompile(`segments: active-only \([^)]+\)`)

// relayUnannotatedSegmentLoops returns the lines of loops over a .Segments
// field that do not say why the running topology alone is enough.
func relayUnannotatedSegmentLoops(fset *token.FileSet, file *ast.File) []int {
	annotated := map[int]bool{}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if relaySegmentsActiveOnly.MatchString(c.Text) {
				annotated[fset.Position(group.End()).Line] = true
				annotated[fset.Position(c.Slash).Line] = true
			}
		}
	}
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		loop, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		sel, ok := loop.X.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Segments" {
			return true
		}
		line := fset.Position(loop.For).Line
		if !annotated[line] && !annotated[line-1] {
			lines = append(lines, line)
		}
		return true
	})
	return lines
}

// A rule's prepared and leaving segments hold ports and node records too, so
// every loop over rule.Segments alone must be a deliberate choice.
func TestRelaySegmentLoopsDeclareScope(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, line := range relayUnannotatedSegmentLoops(fset, file) {
			t.Errorf("%s:%d ranges over .Segments without a \"// segments: active-only (<reason>)\" comment; use relayRuleAllSegments, relayRuleEachSegment or relayRuleEachLiveSegment unless only the running topology matters", name, line)
		}
	}
	if checked == 0 {
		t.Fatal("no source files checked")
	}
}

func TestRelaySegmentLoopGuardCatchesBareLoop(t *testing.T) {
	const src = `package control

func bare(rule UserRule) {
	for _, seg := range rule.Segments {
		_ = seg
	}
}

func noted(rule UserRule) {
	// segments: active-only (the running topology alone)
	for _, seg := range rule.Segments {
		_ = seg
	}
	for range rule.Segments { // segments: active-only (same line)
	}
}

func reasonless(rule UserRule) {
	// segments: active-only ()
	for _, seg := range rule.Segments {
		_ = seg
	}
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	got := relayUnannotatedSegmentLoops(fset, file)
	if len(got) != 2 || got[0] != 4 || got[1] != 20 {
		t.Fatalf("unannotated lines = %v, want [4 20]", got)
	}
}
