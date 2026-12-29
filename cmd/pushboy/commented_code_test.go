package main

import (
	"bytes"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestSourceComments(t *testing.T) {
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
		if goFile {
			for _, line := range disallowedGoComments(src) {
				t.Errorf("%s:%d: remove Go comment or use a standalone reference URL", path, line)
			}
			return nil
		}
		live, commented := markedCodeLines(string(src), prefix, pattern)
		if commented > live {
			t.Errorf("%s has %d commented-out code lines and %d live code lines", path, commented, live)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

var goDirective = regexp.MustCompile(`^//(?:(?:go:(?:build|debug|embed|generate|linkname|wasmimport|wasmexport)| \+build)[ \t]+\S.*|go:(?:noescape|noinline|nosplit|uintptrescapes))$`)
var sourceLink = regexp.MustCompile(`^https?://[^\s/?#]+(?:[/?#]\S*)?$`)

func disallowedGoComments(src []byte) []int {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var lexer scanner.Scanner
	lexer.Init(file, src, nil, scanner.ScanComments)

	var lines []int
	for {
		pos, kind, literal := lexer.Scan()
		if kind == token.EOF {
			return lines
		}
		if kind != token.COMMENT {
			continue
		}
		link := strings.TrimPrefix(literal, "//")
		if strings.HasPrefix(literal, "/*") {
			link = strings.TrimSuffix(literal[2:], "*/")
		}
		offset := file.Offset(pos)
		start := bytes.LastIndexByte(src[:offset], '\n') + 1
		line, _, _ := bytes.Cut(src[start:], []byte("\n"))
		standalone := strings.TrimSpace(string(line)) == literal
		allowed := goDirective.MatchString(literal) || sourceLink.MatchString(strings.TrimSpace(link))
		if !standalone || !allowed {
			lines = append(lines, file.PositionFor(pos, false).Line)
		}
	}
}

func TestGoCommentRules(t *testing.T) {
	src := []byte(`//go:build linux
// +build linux

package test
//go:embed data.json
var contents string
var text = "// literal /* ignored */"
// https://example.com/doc#format
/* https://example.com/doc */
// Old worker implementation retained for reference.
// func work() {
//     if ready() {
//         run()
//     }
//     cleanup()
// }
var answer = 42 // prose
/* disabled
code */
// https://example.com/doc with extra words
//go:invented
//nolint:errorlint
var n = 1 // https://example.com/doc
/* https://example.com/doc */ var m = n
//go:norace
//go:nocheckptr
//lint:ignore SA1000 temporary
var build = 1 //go:build linux
`)
	want := []int{10, 11, 12, 13, 14, 15, 16, 17, 18, 20, 21, 22, 23, 24, 25, 26, 27, 28}
	if got := disallowedGoComments(src); !slices.Equal(got, want) {
		t.Fatalf("unexpected comment lines %v, want %v", got, want)
	}
}

var isWorkflowRun = regexp.MustCompile(`^(?:-\s+)?run:\s*[|>][+\-0-9]*(?:\s+#.*)?$`)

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
