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

func checkComments(revisions, path string) {
	marker := hashComment
	switch filepath.Ext(path) {
	case ".sh", ".jq", ".yaml", ".yml", ".toml", ".mk":
	case ".sql":
		marker = sqlComment
	default:
		if path != "Makefile" && path != "Dockerfile" && path != ".env.example" && !strings.HasPrefix(path, ".githooks/") {
			return
		}
	}
	diff := git("diff", "--no-color", "--no-renames", "-U0", revisions, "--", path)
	first := false
	for line := range strings.SplitSeq(string(diff), "\n") {
		if strings.HasPrefix(line, "@@ ") {
			first = strings.Contains(line, " +1,") || strings.Contains(line, " +1 @@")
			continue
		}
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		added := strings.TrimSpace(line[1:])
		directive := first && (added == "#!/bin/sh" || added == "#!/usr/bin/env sh" || added == "#!/usr/bin/env bash" || added == "#!/bin/bash" ||
			path == "Dockerfile" && strings.HasPrefix(added, "# syntax=docker/dockerfile:"))
		first = false
		if directive || !marker.MatchString(quoted.ReplaceAllString(added, "x")) {
			continue
		}
		if !sourceURL.MatchString(added) {
			log.Fatalf("::error::Remove the new code comment or lint suppression in %q.", path)
		}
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
		checkComments(revisions, path)
		switch strings.ToLower(filepath.Ext(path)) {
		case ".md", ".markdown":
			if parts[4] == "A" {
				markdown = append(markdown, path)
			}
			continue
		case ".sql":
		case ".go", ".sh", ".yaml", ".yml":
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
