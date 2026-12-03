package main

import (
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestNoMostlyCommentedOutSourceFiles(t *testing.T) {
	repo := os.DirFS("../..")
	err := fs.WalkDir(repo, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != "." && entry.Name() != ".githooks" && entry.Name() != ".github" &&
				(strings.HasPrefix(entry.Name(), ".") || entry.Name() == "vendor") {
				return fs.SkipDir
			}
			return nil
		}
		goFile := strings.HasSuffix(path, ".go")
		prefix, pattern := sourceCommentPattern(path)
		if !goFile && pattern == nil {
			return nil
		}
		src, err := fs.ReadFile(repo, path)
		if err != nil {
			return err
		}
		var live, commented int
		if goFile {
			live, commented = goCodeLines(src)
		} else {
			live, commented = markedCodeLines(string(src), prefix, pattern)
		}
		if commented > live {
			t.Errorf("%s has %d commented-out code lines and %d live code lines", path, commented, live)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func goCodeLines(src []byte) (live, commented int) {
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	var lexer scanner.Scanner
	lexer.Init(file, src, nil, scanner.ScanComments)

	var comments []string
	lastLiveLine := 0
	for {
		pos, kind, literal := lexer.Scan()
		if kind == token.COMMENT {
			body := strings.TrimPrefix(literal, "//")
			body = strings.TrimSuffix(strings.TrimPrefix(body, "/*"), "*/")
			comments = append(comments, strings.Split(body, "\n")...)
			continue
		}
		if kind == token.SEMICOLON && literal == "\n" {
			continue
		}
		commented += countGoCommentLines(comments)
		comments = comments[:0]
		if kind == token.EOF {
			return live, commented
		}
		line := file.Line(pos)
		endLine := line + strings.Count(literal, "\n")
		live += endLine - max(line, lastLiveLine+1) + 1
		lastLiveLine = endLine
	}
}

func TestGoCommentedCodeAfterProse(t *testing.T) {
	live, commented := goCodeLines([]byte(`package main
// Old worker implementation retained for reference.
// func work() {
//     if ready() {
//         run()
//     }
//     cleanup()
// }
`))
	if live != 1 || commented != 6 {
		t.Fatalf("got %d live and %d commented-out lines, want 1 and 6", live, commented)
	}
}

func countGoCommentLines(lines []string) int {
	for index, line := range lines {
		if index > 0 && !goDeclaration.MatchString(strings.TrimSpace(line)) {
			continue
		}
		if !parsesAsGo(strings.Join(lines[index:], "\n")) {
			continue
		}
		count := 0
		for _, line := range lines[index:] {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "//") {
				count++
			}
		}
		return count
	}
	return 0
}

var isWorkflowRun = regexp.MustCompile(`^(?:-\s+)?run:\s*[|>][+\-0-9]*(?:\s+#.*)?$`)

var goDeclaration = regexp.MustCompile(`^(?:package|import|var|const|type|func)\s`)

func parsesAsGo(source string) bool {
	program := source
	if !strings.HasPrefix(strings.TrimSpace(program), "package ") {
		program = "package comment\n" + program
	}
	if file, err := parser.ParseFile(token.NewFileSet(), "", program, parser.SkipObjectResolution); err == nil && len(file.Decls) > 0 {
		return true
	}

	expr, err := parser.ParseExpr("func() {\n" + source + "\n}")
	if err != nil {
		return false
	}
	for _, stmt := range expr.(*ast.FuncLit).Body.List {
		switch stmt := stmt.(type) {
		case *ast.EmptyStmt:
		case *ast.ExprStmt:
			if _, ok := stmt.X.(*ast.CallExpr); ok {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// Recognize explicit command/statement forms rather than prose after a marker.
var (
	shellCode     = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*=|(?:export|readonly)\s+\w+=|(?:if|elif|while)\s+.*;\s*(?:then|do)\b|(?:then|else|fi|do|done|esac)\s*$|(?:echo|printf|exit|cd|mkdir|rm|cp|mv|curl|exec|set|trap)\s+(?:["'$-]|[./]|[0-9]+\s*$)|(?:git\s+(?:add|commit|fetch|init|push)|go\s+(?:build|fmt|mod|run|test|vet)|docker\s+(?:build|compose|push|run))\b)`)
	sqlCode       = regexp.MustCompile(`(?i)^(?:SELECT\s+.*(?:\bFROM\b|;)|WITH\s+\w+\s+AS\s*\(|INSERT\s+INTO|DELETE\s+FROM|UPDATE\s+\w+\s+SET|(?:CREATE|DROP|ALTER|TRUNCATE)\s+(?:TABLE|SCHEMA|TYPE|INDEX|UNIQUE\s+INDEX|VIEW|FUNCTION|TRIGGER|EXTENSION)|(?:BEGIN|COMMIT|ROLLBACK);|DO\s+\$)`)
	makeCode      = regexp.MustCompile(shellCode.String() + `|^(?:[.A-Za-z0-9_/$()-]+(?:[ \t]+[.A-Za-z0-9_/$()-]+)*:(?:\s|$)|[A-Za-z_][A-Za-z0-9_]*\s*[:?+]?=|@?(?:go|sh|bash|make|golangci-lint)\s+\S)`)
	yamlCode      = regexp.MustCompile(`^(?:-\s+)?(?:[a-zA-Z_./][a-zA-Z0-9_./{}-]*:\s*(?:$|\S)|\$\{\{)`)
	tomlCode      = regexp.MustCompile(`^(?:\[+[A-Za-z0-9_.-]+\]+|[A-Za-z_][A-Za-z0-9_.-]*\s*=)`)
	containerCode = regexp.MustCompile(`^(?:FROM|RUN|COPY|ADD|USER|WORKDIR|ENTRYPOINT|CMD|EXPOSE|ENV|ARG|HEALTHCHECK|LABEL|VOLUME)\s+\S`)
)

func TestCommentedWorkflowRun(t *testing.T) {
	source := `name: CI
steps:
  - run: |
      cat <<'EOF' >> "$GITHUB_STEP_SUMMARY"
      # run: |
      #   ./example
      EOF
  # - run: |
  #     ./first
  #     ./second
  # Separate operator note.
`
	live, disabled := markedCodeLines(source, "#", yamlCode)
	if live != 7 || disabled != 3 {
		t.Fatalf("got %d live and %d disabled lines, want 7 and 3", live, disabled)
	}
}

func sourceCommentPattern(path string) (string, *regexp.Regexp) {
	switch {
	case strings.HasSuffix(path, ".sh"), strings.HasPrefix(path, ".githooks/"):
		return "#", shellCode
	case strings.HasSuffix(path, ".sql"):
		return "--", sqlCode
	case path == "Makefile" || strings.HasSuffix(path, ".mk"):
		return "#", makeCode
	case strings.HasSuffix(path, ".yaml"), strings.HasSuffix(path, ".yml"):
		return "#", yamlCode
	case strings.HasSuffix(path, ".toml"):
		return "#", tomlCode
	case path == "Dockerfile":
		return "#", containerCode
	default:
		return "", nil
	}
}

func markedCodeLines(source, prefix string, pattern *regexp.Regexp) (live, commented int) {
	inBlock := false
	disabledRunIndent, liveRunIndent := -1, -1
	for raw := range strings.SplitSeq(source, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		if liveRunIndent >= 0 && indent > liveRunIndent {
			live++
			continue
		}
		liveRunIndent = -1
		if pattern == yamlCode && isWorkflowRun.MatchString(line) {
			liveRunIndent = indent + len(line) - len(strings.TrimPrefix(line, "- "))
		}
		if prefix == "--" && strings.HasPrefix(line, "/*") {
			inBlock = true
			line = strings.TrimPrefix(line, "/*")
		}
		if inBlock {
			body, after, end := strings.Cut(line, "*/")
			inBlock = !end
			if pattern.MatchString(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), "*"))) {
				commented++
			}
			line = strings.TrimSpace(after)
		}
		if body, ok := strings.CutPrefix(line, prefix); ok {
			content := strings.TrimSpace(body)
			if content == "" {
				continue
			}
			if pattern == yamlCode {
				indent += len(body) - len(strings.TrimLeft(body, " \t"))
				if disabledRunIndent >= 0 && indent > disabledRunIndent {
					if !strings.HasPrefix(content, "#") {
						commented++
					}
					continue
				}
				disabledRunIndent = -1
				if isWorkflowRun.MatchString(content) {
					disabledRunIndent = indent
				}
			}
			if pattern.MatchString(content) {
				commented++
			}
		} else if line != "" {
			disabledRunIndent = -1
			live++
		}
	}
	return live, commented
}
