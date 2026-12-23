package core

import (
	"os"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	textwidth "golang.org/x/text/width"
)

// ---------------------------------------------------------------------------
// East-Asian Width aware visible width measurement.
//
// Supports:
//   - ASCII (width 1)
//   - Control characters (width 0)
//   - Combining marks (width 0)
//   - East-Asian Wide / Fullwidth (width 2)
//   - East-Asian Ambiguous (width 1 or 2, per SetAmbiguousWide)
//   - Emoji basic ranges (width 2)
//   - Emoji presentation sequences (base + U+FE0F) as one 2-cell cluster
//   - Variation selectors / ZWJ (width 0; VS16 upgrades the cluster to width 2)
//   - ANSI CSI/OSC escape sequences (width 0, transparently stripped)
//
// It is intentionally a *subset* of full Unicode UAX #11 — good enough for
// terminal UI. When in doubt, it errs on the side of width 1 to avoid
// truncating too aggressively. BMP symbols such as U+2601 (☁) are narrow
// in isolation; terminals draw the emoji-presentation form (☁ + VS16 = ☁️)
// two cells wide, so measurement must follow the cluster, not the base rune.
// ---------------------------------------------------------------------------

// ambiguousWide controls how East-Asian Ambiguous characters (—, →, ★, ℃,
// ·, …) are measured. Terminals render these as 1 cell (narrow) or 2 cells
// (wide) depending on their locale: CJK-capable terminals following a
// zh/ja/ko locale draw them wide. Width measurement must agree with the
// terminal, or every affected row loses/gains a cell and the layout drifts.
// Default: narrow.
var ambiguousWide atomic.Bool

// SetAmbiguousWide selects how East-Asian Ambiguous characters are measured:
// wide (2 cells, CJK-locale terminals) or narrow (1 cell, default).
func SetAmbiguousWide(wide bool) { ambiguousWide.Store(wide) }

// AmbiguousWide reports the current ambiguous-width mode.
func AmbiguousWide() bool { return ambiguousWide.Load() }

// DetectAmbiguousWideFromEnv infers the ambiguous-width mode from the locale
// environment (LC_ALL > LC_CTYPE > LANG), mirroring how terminals choose
// their own ambiguous-width rendering: zh/ja/ko locales draw ambiguous
// characters wide, other locales narrow. Used by callers that want "auto"
// behavior instead of a hard-coded mode.
func DetectAmbiguousWideFromEnv() bool {
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		value := strings.ToLower(os.Getenv(key))
		if value == "" {
			continue
		}
		return strings.Contains(value, "zh") ||
			strings.Contains(value, "ja") ||
			strings.Contains(value, "ko")
	}
	return false
}

// RuneWidth returns the cell width of a single rune (0, 1, or 2).
func RuneWidth(r rune) int64 {
	if r == 0 {
		return 0
	}
	if r < 0x20 || (r >= 0x7F && r < 0xA0) {
		return 0
	}
	if isZeroWidth(r) {
		return 0
	}
	if isWide(r) {
		return 2
	}
	kind := textwidth.LookupRune(r).Kind()
	// Dingbats / emoji such as ✅ (U+2705) and ❌ (U+274C) are East-Asian Wide
	// but sit outside the hardcoded isWide ranges. Terminals draw them in 2
	// cells; counting them as 1 shifts every subsequent table border.
	if kind == textwidth.EastAsianWide || kind == textwidth.EastAsianFullwidth {
		return 2
	}
	if ambiguousWide.Load() && kind == textwidth.EastAsianAmbiguous {
		return 2
	}
	return 1
}

const (
	runeZWJ  = 0x200D
	runeVS15 = 0xFE0E // text presentation
	runeVS16 = 0xFE0F // emoji presentation
)

// nextCluster returns the display width and byte length of the grapheme-like
// cluster starting at s[i]. A cluster is a base rune plus trailing combining
// marks, variation selectors, skin-tone modifiers, and ZWJ-joined runes.
//
// Terminals draw an emoji-presentation sequence (base + U+FE0F) two cells
// wide even when the base rune itself is narrow (e.g. ☁ + VS16 = ☁️).
// ZWJ sequences such as family emoji are one glyph of width 2.
func nextCluster(s string, i int) (width int64, n int) {
	if i >= len(s) {
		return 0, 0
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && size <= 1 {
		return 0, 1
	}
	pos := i + size
	width = RuneWidth(r)
	sawEmojiVS := false
	sawTextVS := false
	joined := false

	for pos < len(s) {
		nr, nsize := utf8.DecodeRuneInString(s[pos:])
		if nr == utf8.RuneError && nsize <= 1 {
			break
		}
		switch {
		case nr == runeVS16:
			sawEmojiVS = true
			pos += nsize
		case nr == runeVS15:
			sawTextVS = true
			pos += nsize
		case nr == runeZWJ:
			pos += nsize
			if pos >= len(s) {
				break
			}
			br, bsize := utf8.DecodeRuneInString(s[pos:])
			if br == utf8.RuneError && bsize <= 1 {
				break
			}
			pos += bsize
			joined = true
		case isZeroWidth(nr):
			pos += nsize
		default:
			return finalizeClusterWidth(width, sawEmojiVS, sawTextVS, joined), pos - i
		}
	}
	return finalizeClusterWidth(width, sawEmojiVS, sawTextVS, joined), pos - i
}

func finalizeClusterWidth(base int64, emojiVS, textVS, joined bool) int64 {
	if joined || emojiVS {
		return 2
	}
	if textVS {
		return base
	}
	return base
}

func isZeroWidth(r rune) bool {
	// Combining diacritical marks & variation selectors & ZWJ.
	switch {
	case r >= 0x0300 && r <= 0x036F:
		return true
	case r >= 0x0483 && r <= 0x0489:
		return true
	case r >= 0x0591 && r <= 0x05BD:
		return true
	case r == 0x05BF, r == 0x05C1, r == 0x05C2, r == 0x05C4, r == 0x05C5, r == 0x05C7:
		return true
	case r >= 0x0610 && r <= 0x061A:
		return true
	case r >= 0x064B && r <= 0x065F:
		return true
	case r == 0x0670:
		return true
	case r >= 0x06D6 && r <= 0x06DC:
		return true
	case r >= 0x06DF && r <= 0x06E4:
		return true
	case r >= 0x06E7 && r <= 0x06E8:
		return true
	case r >= 0x06EA && r <= 0x06ED:
		return true
	case r == 0x200B, r == 0x200C, r == 0x200D, r == 0x200E, r == 0x200F:
		return true
	case r >= 0x20D0 && r <= 0x20FF: // Combining marks for symbols (keycaps, etc.)
		return true
	case r >= 0x1F3FB && r <= 0x1F3FF: // Emoji Fitzpatrick skin-tone modifiers
		return true
	case r >= 0xE0020 && r <= 0xE007F: // Emoji tag sequences (flags)
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r == 0x2060, r == 0x2061, r == 0x2062, r == 0x2063, r == 0x2064:
		return true
	case r == 0x2066, r == 0x2067, r == 0x2068, r == 0x2069:
		return true
	case r >= 0xFE00 && r <= 0xFE0F:
		return true
	case r == 0xFEFF:
		return true
	case r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	return false
}

// isWide reports whether the rune occupies 2 terminal cells.
// Ranges are the subset of UAX #11 W/F relevant to modern CJK + emoji.
func isWide(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F: // Hangul Jamo
		return true
	case r >= 0x2329 && r <= 0x232A:
		return true
	case r >= 0x2E80 && r <= 0x303E: // CJK Radicals, Kangxi, etc.
		return true
	case r >= 0x3041 && r <= 0x33FF: // Hiragana, Katakana, CJK Symbols, Bopomofo, Hangul Compat Jamo
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Ext A
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xA000 && r <= 0xA4CF: // Yi
		return true
	case r >= 0xAC00 && r <= 0xD7A3: // Hangul Syllables
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compat Ideographs
		return true
	case r >= 0xFE30 && r <= 0xFE4F: // CJK Compat Forms
		return true
	case r >= 0xFF00 && r <= 0xFF60: // Fullwidth Forms
		return true
	case r >= 0xFFE0 && r <= 0xFFE6:
		return true
	case r >= 0x1F300 && r <= 0x1F64F: // Misc Symbols + Emoticons
		return true
	case r >= 0x1F680 && r <= 0x1F6FF: // Transport
		return true
	case r >= 0x1F900 && r <= 0x1F9FF: // Supplemental Symbols
		return true
	case r >= 0x1FA70 && r <= 0x1FAFF: // Symbols & Pictographs Ext A
		return true
	case r >= 0x20000 && r <= 0x2FFFD: // CJK Ext B..F
		return true
	case r >= 0x30000 && r <= 0x3FFFD: // CJK Ext G
		return true
	}
	return false
}

// VisibleWidth returns the number of terminal cells a string occupies,
// ignoring ANSI escape sequences and counting East-Asian wide runes as 2.
func VisibleWidth(s string) int64 {
	var w int64
	i := 0
	for i < len(s) {
		c := s[i]
		if c == 0x1B { // ESC
			adv := SkipAnsiSeq(s, i)
			if adv > 0 {
				i += adv
				continue
			}
		}
		rw, size := nextCluster(s, i)
		if size <= 0 {
			i++
			continue
		}
		w += rw
		i += size
	}
	return w
}

// SkipAnsiSeq returns the number of bytes consumed by an ANSI escape
// starting at s[i], or 0 if s[i] is not the start of an escape sequence.
//
// Recognizes:
//
//	CSI:  ESC '[' ... final byte in 0x40..0x7E
//	OSC:  ESC ']' ... (BEL | ESC '\\')
//	APC:  ESC '_' ... (BEL | ESC '\\')  — used for CURSOR_MARKER
//	DCS:  ESC 'P' ... (BEL | ESC '\\')
//	PM:   ESC '^' ... (BEL | ESC '\\')
//	SS2/SS3: ESC 'N'/'O' + 1 byte
//	Two-byte: ESC <byte>
func SkipAnsiSeq(s string, i int) int {
	if i >= len(s) || s[i] != 0x1B {
		return 0
	}
	if i+1 >= len(s) {
		return 0
	}
	switch s[i+1] {
	case '[':
		j := i + 2
		for j < len(s) {
			b := s[j]
			if b >= 0x40 && b <= 0x7E {
				return j - i + 1
			}
			j++
		}
		return 0 // incomplete CSI — caller treats as pending
	case ']', '_', 'P', '^', 'X':
		j := i + 2
		for j < len(s) {
			if s[j] == 0x07 {
				return j - i + 1
			}
			if s[j] == 0x1B && j+1 < len(s) && s[j+1] == '\\' {
				return j - i + 2
			}
			j++
		}
		return 0 // incomplete string-terminator sequence
	case 'N', 'O':
		if i+2 < len(s) {
			return 3
		}
		return 0
	default:
		return 2
	}
}

// TruncateToWidth truncates s to at most maxWidth terminal cells, preserving
// ANSI codes and appending ellipsis ("…") if truncation occurred.
// Pass "" for ellipsis to disable.
func isSGRReset(seq string) bool {
	if len(seq) < 3 || seq[0] != 0x1B || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	params := seq[2 : len(seq)-1]
	if params == "" {
		return true
	}
	for _, part := range strings.Split(params, ";") {
		if part != "" && part != "0" {
			return false
		}
	}
	return true
}

func TruncateToWidth(s string, maxWidth int64, ellipsis string) string {
	if maxWidth <= 0 {
		return ""
	}
	total := VisibleWidth(s)
	if total <= maxWidth {
		return s
	}
	ellW := VisibleWidth(ellipsis)
	budget := maxWidth - ellW
	if budget < 0 {
		budget = 0
	}

	var b strings.Builder
	b.Grow(len(s))
	var used int64
	i := 0
	style := DefaultStyle

	for i < len(s) {
		c := s[i]
		if c == 0x1B {
			adv := SkipAnsiSeq(s, i)
			if adv > 0 {
				seq := s[i : i+adv]
				if isSGRSequence(s, i, adv) {
					style = ParseSGR(s[i+2:i+adv-1], style)
				}
				b.WriteString(seq)
				i += adv
				continue
			}
		}
		rw, size := nextCluster(s, i)
		if size <= 0 {
			i++
			continue
		}
		if used+rw > budget {
			break
		}
		b.WriteString(s[i : i+size])
		used += rw
		i += size
	}

	if !style.Equal(DefaultStyle) {
		b.WriteString(ansiReset)
	}
	b.WriteString(ellipsis)
	return b.String()
}

// PadToWidth right-pads s with spaces until its visible width equals width.
// If s is already wider it is returned unchanged.
func PadToWidth(s string, width int64) string {
	if width <= 0 {
		// Guard against a negative width: strings.Repeat would panic with
		// "negative Repeat count" on mid-resize viewport tears.
		return s
	}
	vw := VisibleWidth(s)
	if vw >= width {
		return s
	}
	return s + strings.Repeat(" ", int(width-vw))
}

// SliceByColumn returns the substring covering visible columns [start, end).
// ANSI escapes inside the range are preserved; active SGR styles are reopened
// at the start of the slice and reset at the end when still non-default.
func SliceByColumn(s string, start, end int64) string {
	if end <= start {
		return ""
	}
	var b strings.Builder
	var col int64
	i := 0
	style := DefaultStyle
	emittedStyle := false
	openStyles := false

	for i < len(s) {
		c := s[i]
		if c == 0x1B {
			adv := SkipAnsiSeq(s, i)
			if adv > 0 {
				if isSGRSequence(s, i, adv) {
					style = ParseSGR(s[i+2:i+adv-1], style)
					if col >= start && col < end && emittedStyle {
						b.WriteString(s[i : i+adv])
						openStyles = !style.Equal(DefaultStyle)
					}
				} else if col >= start && col < end {
					b.WriteString(s[i : i+adv])
				}
				i += adv
				continue
			}
		}
		rw, size := nextCluster(s, i)
		if size <= 0 {
			i++
			continue
		}
		if col+rw > end {
			break
		}
		if col >= start {
			if !emittedStyle {
				if !style.Equal(DefaultStyle) {
					b.WriteString(RenderSGR(DefaultStyle, style))
					openStyles = true
				}
				emittedStyle = true
			}
			b.WriteString(s[i : i+size])
		}
		col += rw
		i += size
	}
	if openStyles && !isSGRReset(b.String()) {
		b.WriteString(ansiReset)
	}
	return b.String()
}

// WrapAnsi hard-wraps text to at most width cells per line, preserving ANSI
// styles across line breaks (each wrapped line reopens the active SGR state
// and appends a reset).
//
// This is a minimal word-break implementation: it breaks on whitespace when
// possible, otherwise breaks in the middle of a word/glyph.
func WrapAnsi(text string, width int64) []string {
	if width <= 0 {
		return []string{text}
	}
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		lines = append(lines, wrapOneLine(para, width)...)
	}
	return lines
}

func wrapOneLine(line string, width int64) []string {
	if width <= 0 || VisibleWidth(line) <= width {
		return []string{line}
	}
	var out []string
	var cur strings.Builder
	var curW int64
	style := DefaultStyle
	lineStyleOpen := false

	// Track the last whitespace opportunity inside the current line buffer.
	wsBufLen := -1
	wsSrcEnd := -1
	wsStyle := DefaultStyle

	trimBufRight := func(s string) string {
		return strings.TrimRight(s, " \t")
	}
	flush := func(seg string, endStyle Style) {
		if lineStyleOpen && !endStyle.Equal(DefaultStyle) {
			seg += ansiReset
		}
		out = append(out, seg)
		cur.Reset()
		curW = 0
		wsBufLen = -1
		wsSrcEnd = -1
		lineStyleOpen = false
	}
	ensureStyle := func() {
		if !lineStyleOpen && !style.Equal(DefaultStyle) {
			cur.WriteString(RenderSGR(DefaultStyle, style))
			lineStyleOpen = true
		}
	}

	i := 0
	for i < len(line) {
		if line[i] == 0x1B {
			adv := SkipAnsiSeq(line, i)
			if adv > 0 {
				if isSGRSequence(line, i, adv) {
					style = ParseSGR(line[i+2:i+adv-1], style)
					if cur.Len() > 0 {
						cur.WriteString(line[i : i+adv])
						lineStyleOpen = !style.Equal(DefaultStyle)
					}
				} else {
					cur.WriteString(line[i : i+adv])
				}
				i += adv
				continue
			}
		}
		r, _ := utf8.DecodeRuneInString(line[i:])
		rw, size := nextCluster(line, i)
		if size <= 0 {
			i++
			continue
		}
		if curW > 0 && curW+rw > width {
			if wsBufLen >= 0 {
				prefix := trimBufRight(cur.String()[:wsBufLen])
				remainder := cur.String()[wsBufLen:]
				_ = wsSrcEnd
				flush(prefix, wsStyle)
				// Skip leading whitespace in the remainder, preserving ANSI sequences.
				if strings.TrimLeft(StripAnsi(remainder), " \t") != "" {
					cur.WriteString(strings.TrimLeft(remainder, " \t"))
					curW = VisibleWidth(cur.String())
					lineStyleOpen = !style.Equal(DefaultStyle)
				}
			} else {
				flush(cur.String(), style)
			}
			// Skip leading whitespace at the start of the newly wrapped line.
			if curW == 0 && (r == ' ' || r == '\t') {
				i += size
				continue
			}
			// If remainder still overflows with the incoming glyph, wrap again.
			if curW > 0 && curW+rw > width {
				flush(cur.String(), style)
			}
		}
		ensureStyle()
		cur.WriteString(line[i : i+size])
		curW += rw
		if r == ' ' || r == '\t' {
			wsBufLen = cur.Len()
			wsSrcEnd = i + size
			wsStyle = style
		}
		i += size
	}
	if cur.Len() > 0 || len(out) == 0 {
		seg := cur.String()
		if lineStyleOpen && !style.Equal(DefaultStyle) {
			seg += ansiReset
		}
		out = append(out, seg)
	}
	return out
}

// findBreakColumn returns the column at which to wrap the string: the column
// right after the last whitespace that fits within width. Falls back to the
// current column before an overflowing glyph so wide runes are never dropped.
func findBreakColumn(s string, width int64) int64 {
	var col int64
	var lastWS int64 = -1
	i := 0
	for i < len(s) {
		c := s[i]
		if c == 0x1B {
			adv := SkipAnsiSeq(s, i)
			if adv > 0 {
				i += adv
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			i++
			continue
		}
		rw, n := nextCluster(s, i)
		if n <= 0 {
			i++
			continue
		}
		if col+rw > width {
			if lastWS > 0 {
				return lastWS
			}
			if col > 0 {
				return col
			}
			return rw
		}
		if r == ' ' || r == '\t' {
			lastWS = col + rw
		}
		col += rw
		i += n
	}
	return col
}

// ansiReset is kept local to avoid importing from style.go which uses a lowercase name.
const ansiReset = "\x1b[0m"

func StripAnsi(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] == 0x1B {
			adv := SkipAnsiSeq(s, i)
			if adv > 0 {
				i += adv
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
