package main

import (
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var sql = regexp.MustCompile(`(?i)\b(SELECT\s*[(]|SELECT\s+(DISTINCT\s+)?([0-9$*'"]|[\w.]+\s*([(,]|\s+(AS|FROM)\b|$))|` +
	`INSERT\s+INTO|DELETE\s+FROM|UPDATE\s+[\w."]+(\s+\w+)?\s+SET|` +
	`WHERE\s+(NOT\s+)?([(]|EXISTS\s*[(]|[\w."]+\s*([=<>!~]|\s+(IS|IN|LIKE|ILIKE|BETWEEN|AND|OR)\b))|` +
	`JOIN\s+(LATERAL\b|[\w."]+(\s+(AS\s+)?\w+)?\s+(ON|USING)\b)|CROSS\s+JOIN\b|` +
	`RETURNING\s+|GROUP\s+BY|ORDER\s+BY|ON\s+CONFLICT|TRUNCATE\s+|FOR\s+UPDATE|(LIMIT|OFFSET)\s+[\d$]|` +
	`(CREATE|ALTER|DROP)\s+(UNIQUE\s+)?(DATABASE|TABLE|INDEX|SCHEMA|FUNCTION|TRIGGER|VIEW|TYPE|EXTENSION))`)

var jqFilter = regexp.MustCompile(`\bselect\(\s*(?:\.[[:alpha:]_]|length\b|test\()`)

func git(args ...string) []byte {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		log.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

func queries(blob, path string) []string {
	if strings.Trim(blob, "0") == "" {
		return nil
	}
	src := git("cat-file", "blob", blob)
	var result []string
	if !strings.HasSuffix(path, ".go") {
		blocks := regexp.MustCompile(`(?im)<<-?\s*['"]?SQL['"]?[^\n]*\n[\s\S]*?^\s*SQL\s*$`)
		result = blocks.FindAllString(string(src), -1)
		fragments := regexp.MustCompile(`"[^"]*"|'[^']*'|[^\n"']+`).FindAllString(string(src), -1)
		for _, line := range fragments {
			if sql.MatchString(jqFilter.ReplaceAllString(line, "")) {
				result = append(result, line)
			}
		}
		return result
	}
	var lexer scanner.Scanner
	lexer.Init(token.NewFileSet().AddFile(path, -1, len(src)), src, nil, 0)
	for {
		_, kind, literal := lexer.Scan()
		if kind == token.EOF {
			if lexer.ErrorCount > 0 {
				log.Fatalf("Cannot scan %q", path)
			}
			return result
		}
		if kind == token.STRING {
			value, err := strconv.Unquote(literal)
			if err != nil {
				log.Fatal(err)
			}
			if sql.MatchString(value) {
				result = append(result, value)
			}
		}
	}
}

func measured(value string) bool {
	matches := func(pattern string) bool { return regexp.MustCompile("(?i)" + pattern).MatchString(value) }
	if !matches(`\b\d+(\.\d+)?\s*(µs|μs|us|ns|ms|s|sec|seconds)\b`) {
		return false
	}
	plan := matches(`\b(plan[:=]\s*\w+|scan|join|sort|aggregate|update|delete|insert|result|limit)\b`)
	rows := matches(`\b(\d+ rows?|rows[:=]\s*\d+)\b`)
	buffers := matches(`\b(\d+ buffers?|(buffers|hit|read)[:=]\s*\d+)\b`)
	link := matches(`\bplan\b.*https://[\w.-]+/\S+`)
	ddl := matches(`\bddl\b.*\blocks?[:=]\s*\w`)
	return plan && rows && buffers || link || ddl
}

func review(body, base, head string, sqlChanged bool, markdown []string) {
	body = regexp.MustCompile(`(?s)<!--.*?(-->|$)`).ReplaceAllString(body, "")
	fields := map[string]string{}
	section := ""
	fence := ""
	marker := regexp.MustCompile("^([`]{3,}|~{3,})")
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimRight(line, "\r \t")
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence) == "" {
				fence = ""
			}
		} else if opening := marker.FindString(trimmed); opening != "" {
			fence = opening
		} else if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") {
			section = line
		} else if strings.HasPrefix(line, "- ") {
			name, value, _ := strings.Cut(line[2:], ":")
			fields[section+"/"+name] = strings.TrimSpace(value)
		}
	}
	placeholder := regexp.MustCompile(`(?i)^<|\b(tbd|todo|n/?a)\b|(^|[:=]\s*)(to do|none|pending|unknown|placeholder)\b`)
	require := func(section, field string) string {
		value := strings.TrimSpace(fields["## "+section+"/"+field])
		if placeholder.MatchString(strings.Trim(value, " *_`")) || !regexp.MustCompile(`[[:alpha:]]+ .*[[:alpha:]]+`).MatchString(value) {
			log.Fatalf("::error::Explain '- %s:' under '## %s'.", field, section)
		}
		return value
	}
	for _, field := range []string{"Independent review", "Callers", "Failure and concurrency"} {
		require("Scope", field)
	}
	for _, path := range markdown {
		if !strings.Contains(require("Scope", "Markdown"), path) {
			log.Fatalf("::error::Justify adding %q under '- Markdown:' in '## Scope'.", path)
		}
	}
	switch strings.ToLower(fields["## Verification/Bug fix"]) {
	case "yes":
		value := require("Verification", "Reproduction")
		detail, found := strings.CutPrefix(value, base+" `")
		command, failure, ok := strings.Cut(detail, "` failed with ")
		if !found || !ok || strings.TrimSpace(command) == "" || placeholder.MatchString(strings.TrimSpace(command)) || placeholder.MatchString(failure) || len(strings.Fields(failure)) < 2 {
			log.Fatalf("::error::Record '- Reproduction: %s `command` failed with <observed failure>' under '## Verification'.", base)
		}
	case "no":
	default:
		log.Fatal("::error::Declare '- Bug fix: yes' or '- Bug fix: no' under '## Verification'.")
	}
	if !sqlChanged {
		return
	}
	require("SQL performance", "Why")
	for field, sha := range map[string]string{"Before": base, "After": head} {
		value := strings.Trim(fields["## SQL performance/"+field], " *_`")
		if placeholder.MatchString(value) || !strings.Contains(value, sha) || !measured(value) {
			log.Fatalf("::error::Complete '- %s:' under '## SQL performance'. Include %s, latency and a plan with rows and buffers, a plan link or DDL lock details.", field, sha)
		}
	}
}

var sourceURL = regexp.MustCompile(`^(?:#|--|/\*)\s*https?://[^\s/?#]+(?:[/?#]\S*)?(?:\s*\*/)?$`)
var quoted = regexp.MustCompile(`"([^"\\]|\\.)*"|'[^']*'`)
var hashComment = regexp.MustCompile(`(^|[ \t])#`)
var sqlComment = regexp.MustCompile(`--|/\*`)

var hunk = regexp.MustCompile(`(?m)^@@ -[0-9,]+ \+(\d+)(?:,(\d+))? @@`)
var runBlock = regexp.MustCompile(`^(- +)?run:\s*[|>]`)
var shellToken = regexp.MustCompile(`\(\(|\)\)|<<<|<<-?|\\.|['"#]`)
var heredocWord = regexp.MustCompile(`^[ \t]*['"]?([A-Za-z_]\w*)`)

type shellLiteral struct {
	quote, heredoc  string
	arithmeticDepth int
}

func (s *shellLiteral) hasComment(line string) bool {
	if s.heredoc != "" {
		if line == s.heredoc {
			s.heredoc = ""
		}
		return false
	}
	for _, match := range shellToken.FindAllStringIndex(line, -1) {
		word := line[match[0]:match[1]]
		switch {
		case s.quote != "":
			if word == s.quote {
				s.quote = ""
			}
		case word == "((":
			s.arithmeticDepth++
		case word == "))" && s.arithmeticDepth > 0:
			s.arithmeticDepth--
		case (word == "<<" || word == "<<-") && s.arithmeticDepth == 0:
			if delimiter := heredocWord.FindStringSubmatch(line[match[1]:]); delimiter != nil {
				s.heredoc = delimiter[1]
			}
		case word == "'" || word == "\"":
			s.quote = word
		case word == "#" && (match[0] == 0 || line[match[0]-1] == ' ' || line[match[0]-1] == '\t'):
			return true
		}
	}
	return false
}

func checkComments(revisions, path, blob string) {
	if strings.Trim(blob, "0") == "" {
		return
	}
	shell := strings.HasSuffix(path, ".sh") || strings.HasPrefix(path, ".githooks/")
	workflow := strings.HasPrefix(path, ".github/workflows/")
	marker := hashComment
	switch filepath.Ext(path) {
	case ".sh", ".jq", ".yaml", ".yml", ".toml", ".mk":
	case ".sql":
		marker = sqlComment
	default:
		if path != "Makefile" && path != "Dockerfile" && path != ".env.example" && !shell {
			return
		}
	}
	diff := git("diff", "--no-color", "--no-renames", "-U0", revisions, "--", path)
	added := map[int]bool{}
	for _, m := range hunk.FindAllStringSubmatch(string(diff), -1) {
		start, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		for i := range count {
			added[start+i] = true
		}
	}
	var literal shellLiteral
	runIndent := -1
	for i, raw := range strings.Split(string(git("cat-file", "blob", blob)), "\n") {
		line := strings.TrimSpace(raw)
		if workflow && line != "" {
			indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
			if indent <= runIndent {
				runIndent = -1
			}
			if runIndent < 0 && runBlock.MatchString(line) {
				literal = shellLiteral{}
				runIndent = indent + strings.Index(line, "run:")
			}
		}
		if shell || runIndent >= 0 {
			if !literal.hasComment(line) {
				continue
			}
		} else if !marker.MatchString(quoted.ReplaceAllString(line, "x")) {
			continue
		}
		if !added[i+1] || sourceURL.MatchString(line) {
			continue
		}
		if i == 0 && (line == "#!/bin/sh" || line == "#!/usr/bin/env sh" || line == "#!/usr/bin/env bash" || line == "#!/bin/bash" ||
			path == "Dockerfile" && strings.HasPrefix(line, "# syntax=docker/dockerfile:")) {
			continue
		}
		log.Fatalf("::error::Remove the new code comment or lint suppression in %q at line %d.", path, i+1)
	}
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: sqlreview BASE HEAD")
	}
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		log.Fatal(err)
	}
	base := strings.TrimSpace(string(git("rev-parse", "--verify", os.Args[1]+"^{commit}")))
	head := strings.TrimSpace(string(git("rev-parse", "--verify", os.Args[2]+"^{commit}")))
	revisions := base + "..." + head
	diff := git("diff", "--raw", "--no-renames", "--no-abbrev", "-z", revisions)
	changes := strings.Split(string(diff), "\x00")
	var markdown []string
	var sqlChanged bool
	for i := 0; i+1 < len(changes); i += 2 {
		parts, path := strings.Fields(changes[i]), changes[i+1]
		checkComments(revisions, path, parts[3])
		switch strings.ToLower(filepath.Ext(path)) {
		case ".md", ".markdown":
			if parts[4] == "A" {
				markdown = append(markdown, path)
			}
			continue
		case ".sql":
		case ".yaml", ".yml":
			if !strings.HasPrefix(path, ".github/workflows/") {
				continue
			}
			fallthrough
		case ".go", ".sh":
			if path == "scripts/test-sql-review.sh" || slices.Equal(queries(parts[2], path), queries(parts[3], path)) {
				continue
			}
		default:
			continue
		}
		fmt.Printf("SQL change in %q\n", path)
		sqlChanged = true
	}
	review(string(body), base, head, sqlChanged, markdown)
}
