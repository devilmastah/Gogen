package agent

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

const utf8BOM = "\uFEFF"

// The text tools expose LF to the model. Only CRLF is interchangeable with
// LF: an isolated carriage return may be data, even at the very end of a file.
func normalizeCRLF(s string) string {
	if !strings.Contains(s, "\r\n") {
		return s
	}
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func newTextScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 10*1024*1024)
	first := true
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		// ScanLines also drops a final bare CR on an unterminated line.
		n, line, err := bufio.ScanLines(data, atEOF)
		if n > 0 && data[n-1] == '\r' {
			line = data[:n]
		}
		if n > 0 && first {
			first = false
			line = bytes.TrimPrefix(line, []byte(utf8BOM))
		}
		return n, line, err
	})
	return sc
}

// replaceText matches in the same LF view as read_file. Count before
// selecting a match: a byte-exact LF hit and a CRLF hit are still ambiguous.
func replaceText(raw, search, replacement string, all bool) (string, int, error) {
	if search == "" {
		return "", 0, fmt.Errorf("search string must not be empty")
	}
	source := strings.TrimPrefix(raw, utf8BOM)
	view := normalizeCRLF(source)
	search, replacement = normalizeCRLF(search), normalizeCRLF(replacement)
	count := strings.Count(view, search)
	if count == 0 {
		return "", 0, notFoundError(view, search)
	}
	if !all && count > 1 {
		return "", 0, fmt.Errorf("search string appears %d times; set replace_all=true to replace all occurrences, or include more surrounding context so the match is unique", count)
	}
	bom := raw[:len(raw)-len(source)]
	if len(view) == len(source) {
		return bom + strings.ReplaceAll(source, search, replacement), count, nil
	}

	// Only CRLF changes length. Walk the original offsets once, in match
	// order, instead of allocating an offset table for every byte.
	extra := 0
	next := strings.Index(source, "\r\n")
	originalOffset := func(offset int) int {
		for next >= 0 && next < offset+extra {
			extra++
			from := next + 2
			next = strings.Index(source[from:], "\r\n")
			if next >= 0 {
				next += from
			}
		}
		return offset + extra
	}

	// Surrounding context supplied to disambiguate an edit is not new text.
	// Keep identical leading/trailing lines verbatim even inside a match.
	before, after := sharedContext(search, replacement)
	insert := replacement[before : len(replacement)-after]
	var out strings.Builder
	out.Grow(len(raw))
	out.WriteString(bom)
	endings := lineCursor{source: source, next: -1}
	pos, written := 0, 0
	for range count {
		match := pos + strings.Index(view[pos:], search)
		pos = match + len(search)
		start := originalOffset(match + before)
		end := originalOffset(pos - after)
		out.WriteString(source[written:start])
		// A pure append after an unchanged newline inherits that line.
		local := start
		if start == end && before > 0 {
			local--
		}
		endings.write(&out, local, end, insert)
		written = end
	}
	out.WriteString(source[written:])
	return out.String(), count, nil
}

func sharedContext(old, updated string) (before, after int) {
	for i := 0; i < min(len(old), len(updated)) && old[i] == updated[i]; i++ {
		if old[i] == '\n' {
			before = i + 1
		}
	}
	for i := 1; i <= min(len(old), len(updated))-before && old[len(old)-i] == updated[len(updated)-i]; i++ {
		if old[len(old)-i] == '\n' {
			after = i
		}
	}
	return before, after
}

// Cache the next line break across matches. A replace_all with thousands
// of hits on one long line must not rescan its suffix for every insertion.
type lineCursor struct {
	source string
	next   int
	style  string
}

func (c *lineCursor) write(b *strings.Builder, start, end int, insert string) {
	for {
		line, rest, found := strings.Cut(insert, "\n")
		b.WriteString(line)
		if !found {
			return
		}
		if c.next < start {
			i := strings.IndexByte(c.source[start:], '\n')
			if i < 0 {
				c.next = len(c.source)
				i = strings.LastIndexByte(c.source, '\n')
			} else {
				i += start
				c.next = i
			}
			c.style = "\n"
			if i > 0 && c.source[i-1] == '\r' {
				c.style = "\r\n"
			}
		}
		b.WriteString(c.style)
		// Reuse the replaced breaks in order; extra lines inherit the last.
		if c.next+1 < end {
			start = c.next + 1
		}
		insert = rest
	}
}
