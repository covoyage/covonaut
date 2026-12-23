package tools

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// commandAllowed checks every command in a shell syntax tree against an
// allow-list and a deny-list, including commands nested in substitutions.
//
// Matching uses prefix comparison with a word boundary: "git" matches
// "git" and "git status" but not "github". List entries may contain
// spaces (e.g. "rm -rf", "go test").
//
// Deny-list is evaluated first and wins over allow-list: a blocked
// command is rejected even if it also matches an allow-list entry.
//
// Dynamic command names and ANSI-C quoting ($'...') are rejected whenever
// filtering is enabled because their executable cannot be determined safely
// before shell expansion.
func commandAllowed(cmd string, allow, block []string) error {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" || (len(allow) == 0 && len(block) == 0) {
		return nil
	}
	if err := platformCommandAllowed(trimmed, allow, block); err != nil {
		return err
	}

	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(trimmed), "")
	if err != nil {
		return fmt.Errorf("invalid shell syntax: %w", err)
	}

	var checkErr error
	syntax.Walk(file, func(node syntax.Node) bool {
		if checkErr != nil {
			return false
		}
		if stmt, ok := node.(*syntax.Stmt); ok && len(stmt.Redirs) > 0 && len(allow) > 0 {
			call, isCall := stmt.Cmd.(*syntax.CallExpr)
			if stmt.Cmd == nil || (isCall && len(call.Args) == 0) {
				for _, redir := range stmt.Redirs {
					if isFileWriteRedir(redir) {
						checkErr = fmt.Errorf("bare output redirection is not allowed with allow-list")
						return false
					}
				}
			} else {
				for _, redir := range stmt.Redirs {
					if err := checkRedirTarget(redir); err != nil {
						checkErr = err
						return false
					}
				}
			}
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		words := make([]shellWord, len(call.Args))
		for i, word := range call.Args {
			words[i].value, words[i].static = staticShellWord(word)
		}
		if !words[0].static {
			checkErr = fmt.Errorf("dynamic command name is not allowed")
			return false
		}
		for _, denied := range block {
			if commandWordsBlockMatch(words, strings.Fields(denied)) {
				checkErr = fmt.Errorf("command blocked by deny-list: %q", denied)
				return false
			}
		}
		if len(allow) > 0 {
			allowed := false
			for _, candidate := range allow {
				if commandWordsMatch(words, strings.Fields(candidate), false) {
					allowed = true
					break
				}
			}
			if !allowed {
				checkErr = fmt.Errorf("command not in allow-list: %q", words[0].value)
				return false
			}
		}
		return true
	})
	return checkErr
}

type shellWord struct {
	value  string
	static bool
}

func isFileWriteRedir(r *syntax.Redirect) bool {
	if r == nil {
		return false
	}
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrClob, syntax.RdrInOut:
		return true
	case syntax.DplOut:
		if r.Word == nil {
			return true
		}
		val, ok := staticShellWord(r.Word)
		if !ok {
			return true
		}
		if val == "-" || isAllDigits(val) {
			return false
		}
		return true
	default:
		return false
	}
}

func checkRedirTarget(r *syntax.Redirect) error {
	if !isFileWriteRedir(r) || r.Word == nil {
		return nil
	}
	val, ok := staticShellWord(r.Word)
	if !ok {
		return nil
	}
	clean := filepath.Clean(val)
	if clean == "/dev/null" || clean == "/dev/stdout" || clean == "/dev/stderr" || strings.HasPrefix(clean, "/dev/fd/") {
		return nil
	}
	for _, prefix := range []string{"/etc", "/proc", "/sys", "/boot", "/usr", "/bin", "/sbin", "/dev"} {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return fmt.Errorf("redirection to sensitive path %q is not allowed", val)
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func commandWordsBlockMatch(command []shellWord, prefix []string) bool {
	if len(prefix) == 0 || len(command) == 0 {
		return false
	}
	// Strip empty static arguments after the command name (e.g. rm "" -rf /).
	effective := make([]shellWord, 0, len(command))
	effective = append(effective, command[0])
	for _, w := range command[1:] {
		if w.static && w.value == "" {
			continue
		}
		effective = append(effective, w)
	}

	// Normalize command name via filepath.Base when deny entry has no path separator.
	norm := make([]shellWord, len(effective))
	copy(norm, effective)
	if !strings.ContainsAny(prefix[0], `/\`) {
		norm[0].value = filepath.Base(norm[0].value)
	}

	if commandWordsMatch(norm, prefix, true) {
		return true
	}

	// Match reordered or split short flags for multi-word flag blocklist entries
	// such as "rm -rf" catching "rm -r -f", "rm -fr", "rm --recursive --force".
	if len(prefix) >= 2 && norm[0].static && norm[0].value == prefix[0] {
		required := make(map[string]bool)
		allFlags := true
		for _, tok := range prefix[1:] {
			if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" {
				allFlags = false
				break
			}
			for _, flag := range expandShellFlags(norm[0].value, tok) {
				required[flag] = true
			}
		}
		if allFlags && len(required) > 0 {
			seen := make(map[string]bool)
			for _, w := range norm[1:] {
				if !w.static {
					continue
				}
				if w.value == "--" {
					break
				}
				if strings.HasPrefix(w.value, "-") && w.value != "-" {
					for _, flag := range expandShellFlags(norm[0].value, w.value) {
						seen[flag] = true
					}
				}
			}
			matched := true
			for req := range required {
				if !seen[req] {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

func expandShellFlags(cmdName, tok string) []string {
	if strings.HasPrefix(tok, "--") {
		if cmdName == "rm" {
			switch tok {
			case "--recursive":
				return []string{"-r"}
			case "--force":
				return []string{"-f"}
			}
		}
		return []string{tok}
	}
	out := make([]string, 0, len(tok)-1)
	for _, r := range tok[1:] {
		if cmdName == "rm" && r == 'R' {
			r = 'r'
		}
		out = append(out, "-"+string(r))
	}
	return out
}

func commandWordsMatch(command []shellWord, prefix []string, conservativeDynamic bool) bool {
	if len(prefix) == 0 || len(command) < len(prefix) {
		return false
	}
	for i, expected := range prefix {
		if !command[i].static {
			return conservativeDynamic && i > 0
		}
		if command[i].value != expected {
			return false
		}
	}
	return true
}

func staticShellWord(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", false
	}
	var value strings.Builder
	for _, part := range word.Parts {
		if !writeStaticWordPart(&value, part, false) {
			return "", false
		}
	}
	return value.String(), true
}

func writeStaticWordPart(dst io.StringWriter, part syntax.WordPart, inDblQuote bool) bool {
	switch part := part.(type) {
	case *syntax.Lit:
		_, _ = dst.WriteString(unescapeShellLit(part.Value, inDblQuote))
		return true
	case *syntax.SglQuoted:
		if part.Dollar {
			// Reject ANSI-C quoting ($'...') conservatively so hex/octal escapes
			// cannot smuggle blocked or disallowed commands past static analysis.
			return false
		}
		_, _ = dst.WriteString(part.Value)
		return true
	case *syntax.DblQuoted:
		for _, nested := range part.Parts {
			if !writeStaticWordPart(dst, nested, true) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func unescapeShellLit(s string, inDblQuote bool) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '\n' {
				// Line continuation disappears.
				i++
				continue
			}
			if !inDblQuote || next == '"' || next == '\\' || next == '$' || next == '`' {
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
