package skill

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const maxSkillNameLength = 64
const maxSkillDescriptionLength = 1024
const maxSkillFileSize = 2 << 20 // 2 MiB

var skillNamePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

func readSkillFileLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("skill file %q is not a regular file", path)
	}
	if info.Size() > maxSkillFileSize {
		return nil, fmt.Errorf("skill file %q exceeds maximum size of %d bytes", path, maxSkillFileSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSkillFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSkillFileSize {
		return nil, fmt.Errorf("skill file %q exceeds maximum size of %d bytes", path, maxSkillFileSize)
	}
	return data, nil
}

func isUnsafeSkillName(name string) (bool, string) {
	if len(name) > maxSkillNameLength {
		return true, fmt.Sprintf("name exceeds %d characters (%d)", maxSkillNameLength, len(name))
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return true, "name contains forbidden path characters"
	}
	for _, r := range name {
		if unicode.IsSpace(r) {
			return true, "name must not contain whitespace"
		}
	}
	return false, ""
}

func loadSkillFile(path string) (*Skill, []Diagnostic, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	body, err := readSkillFileLimited(abs)
	if err != nil {
		return nil, nil, err
	}
	frontmatter, content, diagnostics := parseFrontmatter(string(body), abs)
	item := Skill{
		Name:                   strings.TrimSpace(frontmatter["name"]),
		Description:            strings.TrimSpace(frontmatter["description"]),
		FilePath:               abs,
		BaseDir:                filepath.Dir(abs),
		Body:                   "",
		License:                strings.TrimSpace(frontmatter["license"]),
		Compatibility:          strings.TrimSpace(frontmatter["compatibility"]),
		AllowedTools:           parseList(frontmatter["allowed-tools"]),
		DisableModelInvocation: parseBool(frontmatter["disable-model-invocation"]),
		Metadata:               parseMetadata(frontmatter["metadata"]),
	}
	if item.Name == "" {
		item.Name = filepath.Base(item.BaseDir)
		diagnostics = append(diagnostics, Diagnostic{
			Path:    abs,
			Message: "missing skill name; defaulting to directory name",
		})
	}
	if unsafe, reason := isUnsafeSkillName(item.Name); unsafe {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    abs,
			Message: reason + "; skipping skill",
		})
		return nil, diagnostics, nil
	}
	if item.Description == "" {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    abs,
			Message: "missing required description; skipping skill",
		})
		return nil, diagnostics, nil
	}
	diagnostics = append(diagnostics, validateSkill(item)...)
	if strings.TrimSpace(content) != "" {
		item.Body = strings.TrimSpace(content)
	}
	return &item, diagnostics, nil
}

func validateSkill(item Skill) []Diagnostic {
	var diagnostics []Diagnostic
	parentDir := filepath.Base(item.BaseDir)
	if item.Name != parentDir {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: fmt.Sprintf("name %q does not match parent directory %q", item.Name, parentDir),
		})
	}
	if len(item.Name) > maxSkillNameLength {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: fmt.Sprintf("name exceeds %d characters (%d)", maxSkillNameLength, len(item.Name)),
		})
	}
	if !skillNamePattern.MatchString(item.Name) {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: "name contains invalid characters (must be lowercase a-z, 0-9, hyphens only)",
		})
	}
	if strings.HasPrefix(item.Name, "-") || strings.HasSuffix(item.Name, "-") {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: "name must not start or end with a hyphen",
		})
	}
	if strings.Contains(item.Name, "--") {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: "name must not contain consecutive hyphens",
		})
	}
	if len(item.Description) > maxSkillDescriptionLength {
		diagnostics = append(diagnostics, Diagnostic{
			Path:    item.FilePath,
			Message: fmt.Sprintf("description exceeds %d characters (%d)", maxSkillDescriptionLength, len(item.Description)),
		})
	}
	return diagnostics
}

func parseFrontmatter(raw string, path string) (map[string]string, string, []Diagnostic) {
	const fence = "---"
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(raw, fence+"\n") {
		return map[string]string{}, raw, nil
	}
	rest := strings.TrimPrefix(raw, fence+"\n")
	end := strings.Index(rest, "\n"+fence+"\n")
	contentStart := -1
	if end >= 0 {
		contentStart = end + len("\n"+fence+"\n")
	} else if strings.HasSuffix(rest, "\n"+fence) {
		end = len(rest) - len("\n"+fence)
		contentStart = len(rest)
	} else if rest == fence {
		end = 0
		contentStart = len(rest)
	}
	if end < 0 {
		return map[string]string{}, raw, []Diagnostic{{
			Path:    path,
			Message: "unterminated frontmatter; treating file as plain body",
		}}
	}
	header := rest[:end]
	content := rest[contentStart:]
	fields, diagnostics := parseFrontmatterFields(header, path)
	return fields, content, diagnostics
}

func parseFrontmatterFields(header string, path string) (map[string]string, []Diagnostic) {
	scanner := bufio.NewScanner(strings.NewReader(header))
	scanner.Buffer(make([]byte, 0, 64*1024), maxSkillFileSize)
	fields := make(map[string]string)
	var diagnostics []Diagnostic
	var currentKey string
	var currentMode string
	var nestedIndent int
	var blockIndent int
	var blockLines []string
	flushBlock := func() {
		if currentKey == "" || (currentMode != "literal" && currentMode != "folded") {
			return
		}
		if currentMode == "literal" {
			fields[currentKey] = strings.Join(blockLines, "\n")
		} else {
			var b strings.Builder
			for i, line := range blockLines {
				if line == "" {
					b.WriteByte('\n')
					continue
				}
				if i > 0 && blockLines[i-1] != "" {
					b.WriteByte(' ')
				}
				b.WriteString(line)
			}
			fields[currentKey] = b.String()
		}
		blockLines = nil
		blockIndent = 0
	}
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if currentKey != "" && (currentMode == "literal" || currentMode == "folded") {
			if trimmed == "" {
				blockLines = append(blockLines, "")
				continue
			}
			if indent > nestedIndent {
				if blockIndent == 0 {
					blockIndent = indent
				}
				strip := blockIndent
				if indent < strip {
					strip = indent
				}
				blockLines = append(blockLines, line[strip:])
				continue
			}
			flushBlock()
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if currentKey != "" && indent > nestedIndent {
			value := stripInlineComment(strings.TrimSpace(line))
			switch currentMode {
			case "list":
				value = strings.TrimSpace(strings.TrimPrefix(value, "-"))
				appendField(fields, currentKey, stripMatchingQuotes(value))
			case "map":
				appendField(fields, currentKey, value)
			default:
				appendField(fields, currentKey, value)
			}
			continue
		}
		currentKey = ""
		currentMode = ""
		nestedIndent = indent

		key, value, ok := strings.Cut(line, ":")
		if !ok {
			diagnostics = append(diagnostics, Diagnostic{
				Path:    path,
				Message: fmt.Sprintf("ignoring malformed frontmatter line %q", trimmed),
			})
			continue
		}
		key = normalizeKey(key)
		value = stripInlineComment(strings.TrimSpace(value))
		switch value {
		case "|", "|-", "|+":
			currentKey = key
			currentMode = "literal"
			nestedIndent = indent
			blockIndent = 0
			blockLines = nil
			fields[key] = ""
		case ">", ">-", ">+":
			currentKey = key
			currentMode = "folded"
			nestedIndent = indent
			blockIndent = 0
			blockLines = nil
			fields[key] = ""
		case "":
			currentKey = key
			currentMode = "map"
			nestedIndent = indent
			fields[key] = ""
		default:
			if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
				fields[key] = strings.TrimSpace(value[1 : len(value)-1])
			} else if strings.HasPrefix(value, "- ") {
				currentKey = key
				currentMode = "list"
				nestedIndent = indent
				fields[key] = stripMatchingQuotes(strings.TrimSpace(strings.TrimPrefix(value, "- ")))
			} else {
				fields[key] = stripMatchingQuotes(value)
			}
		}
	}
	flushBlock()
	if err := scanner.Err(); err != nil {
		return fields, append(diagnostics, Diagnostic{
			Path:    path,
			Message: err.Error(),
		})
	}
	for key, value := range fields {
		fields[key] = strings.TrimRight(value, "\n")
		if key != "description" || !strings.Contains(value, "\n") {
			fields[key] = strings.TrimSpace(fields[key])
		}
	}
	return fields, diagnostics
}

func stripMatchingQuotes(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 {
		if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
			return value[1 : len(value)-1]
		}
	}
	return value
}

func stripInlineComment(value string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble {
			if i == 0 || value[i-1] == ' ' || value[i-1] == '\t' {
				return strings.TrimSpace(value[:i])
			}
		}
	}
	return value
}

func appendField(fields map[string]string, key, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	if existing := strings.TrimSpace(fields[key]); existing != "" {
		fields[key] = existing + "\n" + value
		return
	}
	fields[key] = value
}

func normalizeKey(key string) string {
	key = strings.TrimSpace(strings.Trim(key, `"'`))
	key = strings.ToLower(key)
	key = strings.ReplaceAll(key, "_", "-")
	return key
}

func parseBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var parts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(ch)
			continue
		}
		if (ch == '\n' || ch == ',') && !inSingle && !inDouble {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	parts = append(parts, cur.String())

	out := make([]string, 0, len(parts))
	seen := make(map[string]bool)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "- ") {
			part = strings.TrimSpace(strings.TrimPrefix(part, "- "))
		}
		part = stripMatchingQuotes(part)
		if part == "" || seen[part] {
			continue
		}
		seen[part] = true
		out = append(out, part)
	}
	return out
}

func parseMetadata(value string) map[string]string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	out := make(map[string]string)
	for _, line := range strings.Split(value, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = stripMatchingQuotes(strings.TrimSpace(key))
		val = stripMatchingQuotes(strings.TrimSpace(val))
		if key == "" || val == "" {
			continue
		}
		out[key] = val
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readSkillBody(item Skill) (string, error) {
	body, _, err := readSkillBodyWithDiagnostics(item)
	return body, err
}

func readSkillBodyWithDiagnostics(item Skill) (string, []Diagnostic, error) {
	if item.rootDir != "" {
		realFile, err := withinResolvedRoot(item.FilePath, item.rootDir)
		if err != nil {
			return "", nil, err
		}
		raw, err := readSkillFileLimited(realFile)
		if err != nil {
			return "", nil, err
		}
		_, content, diags := parseFrontmatter(string(raw), item.FilePath)
		return strings.TrimSpace(content), diags, nil
	}
	if strings.TrimSpace(item.Body) != "" {
		return strings.TrimSpace(item.Body), nil, nil
	}
	if strings.TrimSpace(item.FilePath) == "" {
		return "", nil, nil
	}
	raw, err := readSkillFileLimited(item.FilePath)
	if err != nil {
		return "", nil, err
	}
	_, content, diags := parseFrontmatter(string(raw), item.FilePath)
	return strings.TrimSpace(content), diags, nil
}
