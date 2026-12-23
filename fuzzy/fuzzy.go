package fuzzy

import (
	"strings"
	"unicode"
)

// NormalizeForMatch normalizes text for fuzzy comparison.
func NormalizeForMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	lines := strings.Split(normalizeChars(s), "\n")
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRightFunc(line, unicode.IsSpace))
	}
	return b.String()
}

func normalizeChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		nr, skip := normalizeRune(r)
		if skip {
			continue
		}
		b.WriteRune(nr)
	}
	return b.String()
}

func normalizeRune(r rune) (rune, bool) {
	switch r {
	case '\u2018', '\u2019', '\u201A', '\u201B':
		return '\'', false
	case '\u201C', '\u201D', '\u201E', '\u201F':
		return '"', false
	case '\u2013', '\u2014', '\u2015':
		return '-', false
	case '\u00A0', '\u2000', '\u2001', '\u2002', '\u2003', '\u2004',
		'\u2005', '\u2006', '\u2007', '\u2008', '\u2009', '\u200A',
		'\u202F', '\u205F', '\u3000':
		return ' ', false
	case '\r':
		return 0, true
	default:
		return r, false
	}
}

// Find attempts to locate search within content using exact then normalized matching.
func Find(content, search string) (start int64, end int64, found bool) {
	if idx := strings.Index(content, search); idx >= 0 {
		return int64(idx), int64(idx + len(search)), true
	}

	normContent := NormalizeForMatch(content)
	normSearch := NormalizeForMatch(search)
	if normSearch == "" {
		return 0, 0, false
	}

	idx := strings.Index(normContent, normSearch)
	if idx < 0 {
		return 0, 0, false
	}

	origStart := mapNormalizedOffset(content, normContent, idx)
	origEnd := mapNormalizedOffset(content, normContent, idx+len(normSearch))

	return int64(origStart), int64(origEnd), true
}

// Replace replaces the first occurrence of oldText with newText using fuzzy matching.
func Replace(content, oldText, newText string) (string, bool) {
	if strings.Contains(content, oldText) {
		return strings.Replace(content, oldText, newText, 1), true
	}

	start, end, found := Find(content, oldText)
	if !found {
		return content, false
	}

	return content[:start] + newText + content[end:], true
}

func mapNormalizedOffset(original, _ string, normOffset int) int {
	if normOffset <= 0 {
		return 0
	}
	type charEntry struct {
		origStart int
		origEnd   int
		normRune  rune
		normLen   int
	}

	ni := 0
	pos := 0
	for pos < len(original) {
		lineEnd := strings.IndexByte(original[pos:], '\n')
		hasNewline := lineEnd >= 0
		var line string
		var nextPos int
		if hasNewline {
			line = original[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		} else {
			line = original[pos:]
			nextPos = len(original)
		}

		entries := make([]charEntry, 0, len(line))
		byteOff := pos
		for _, r := range line {
			rLen := len(string(r))
			nr, skip := normalizeRune(r)
			if !skip {
				entries = append(entries, charEntry{
					origStart: byteOff,
					origEnd:   byteOff + rLen,
					normRune:  nr,
					normLen:   len(string(nr)),
				})
			}
			byteOff += rLen
		}

		trimmedLen := len(entries)
		for trimmedLen > 0 && unicode.IsSpace(entries[trimmedLen-1].normRune) {
			trimmedLen--
		}

		for i := 0; i < trimmedLen; i++ {
			if ni >= normOffset {
				return entries[i].origStart
			}
			ni += entries[i].normLen
			if ni >= normOffset {
				return entries[i].origEnd
			}
		}

		if hasNewline {
			nlStart := pos + lineEnd
			if ni >= normOffset {
				return nlStart
			}
			ni++
			if ni >= normOffset {
				return nlStart + 1
			}
		}
		pos = nextPos
	}

	return len(original)
}

// LevenshteinDistance computes the edit distance between two strings.
func LevenshteinDistance(a, b string) int64 {
	ra := []rune(a)
	rb := []rune(b)
	la := len(ra)
	lb := len(rb)

	if la == 0 {
		return int64(lb)
	}
	if lb == 0 {
		return int64(la)
	}

	prev := make([]int64, lb+1)
	curr := make([]int64, lb+1)

	for j := 0; j <= lb; j++ {
		prev[j] = int64(j)
	}

	for i := 1; i <= la; i++ {
		curr[0] = int64(i)
		for j := 1; j <= lb; j++ {
			cost := int64(1)
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = minOf(del, ins, sub)
		}
		prev, curr = curr, prev
	}

	return prev[lb]
}

func minOf(a, b, c int64) int64 {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}
