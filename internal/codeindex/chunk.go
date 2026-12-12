package codeindex

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// lineSpan is a 1-based inclusive range in a file.
type lineSpan struct {
	Start int
	End   int
}

// Chunk is one span of a file. Lines are 1-based and inclusive. Hash is the
// SHA-256 of Text, so an unchanged chunk can be reused when the rest of the
// file changes.
type Chunk struct {
	Path  string
	Start int
	End   int
	Hash  string
	Text  string
}

// ChunkSource splits a file into index chunks. With tree-sitter on, and in
// a binary that includes it, a function, method, or type is one chunk, and
// a node longer than lines is split with the line window, including the
// overlap. With tree-sitter off, or a binary built without it, the whole
// file uses that line window. Lines outside a symbol are not their own chunks.
// A file with no symbols uses the line window. A chunk whose text estimates
// over the token budget is split again, on line boundaries and then by
// characters, so one input fits an embedding context. embedTokens 0 uses
// DefaultEmbedTokens.
func ChunkSource(path, text string, lines, overlap, embedTokens int) []Chunk {
	if spans := symbolSpans(path, text); len(spans) > 0 {
		if chunks := chunkSpans(path, text, lines, overlap, spans); len(chunks) > 0 {
			return fitChunks(chunks, embedTokens)
		}
	}
	return fitChunks(ChunkText(path, text, lines, overlap), embedTokens)
}

// estimateEmbedTokens counts one token per byte. That is the most a
// byte-fallback tokenizer emits, so a request kept under its token budget
// cannot reach a larger real token count. An empty text is 0.
func estimateEmbedTokens(text string) int {
	return len(text)
}

// fitChunks splits any chunk over the embedding byte budget. A chunk that
// already fits is returned unchanged, including its hash.
func fitChunks(chunks []Chunk, embedTokens int) []Chunk {
	if len(chunks) == 0 {
		return chunks
	}
	limit := EmbedTokenLimit(embedTokens)
	for _, c := range chunks {
		if len(c.Text) > limit {
			return fitChunksLimit(chunks, limit)
		}
	}
	return chunks
}

func fitChunksLimit(chunks []Chunk, limit int) []Chunk {
	out := make([]Chunk, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, fitOne(c, limit)...)
	}
	return out
}

// fitOne packs lines into pieces of at most limit bytes. A line that is
// itself over the limit is cut on UTF-8 boundaries into its own pieces.
func fitOne(c Chunk, limit int) []Chunk {
	if limit < 1 {
		limit = 1
	}
	if len(c.Text) <= limit {
		return []Chunk{c}
	}
	lines := strings.Split(c.Text, "\n")
	var out []Chunk
	var buf []string
	bufStart := c.Start
	bufLen := 0
	emit := func(end int) {
		if len(buf) == 0 {
			return
		}
		body := strings.Join(buf, "\n")
		out = append(out, Chunk{
			Path: c.Path, Start: bufStart, End: end,
			Hash: chunkHash(body), Text: body,
		})
		buf = buf[:0]
		bufLen = 0
	}
	for i, line := range lines {
		lineNo := c.Start + i
		if len(line) > limit {
			emit(lineNo - 1)
			for _, piece := range splitUTF8(line, limit) {
				out = append(out, Chunk{
					Path: c.Path, Start: lineNo, End: lineNo,
					Hash: chunkHash(piece), Text: piece,
				})
			}
			bufStart = lineNo + 1
			continue
		}
		extra := len(line)
		if len(buf) > 0 {
			extra++
		}
		if len(buf) > 0 && bufLen+extra > limit {
			emit(lineNo - 1)
			bufStart = lineNo
			extra = len(line)
		}
		buf = append(buf, line)
		bufLen += extra
	}
	if len(buf) > 0 {
		emit(c.Start + len(lines) - 1)
	}
	if len(out) == 0 {
		return []Chunk{c}
	}
	return out
}

// splitUTF8 cuts s into pieces of at most maxBytes, without splitting a rune.
// A rune longer than maxBytes is emitted whole.
func splitUTF8(s string, maxBytes int) []string {
	if s == "" {
		return nil
	}
	if maxBytes < 1 {
		maxBytes = 1
	}
	if len(s) <= maxBytes {
		return []string{s}
	}
	var out []string
	b := []byte(s)
	start := 0
	for start < len(b) {
		end := start + maxBytes
		if end > len(b) {
			end = len(b)
		}
		if end < len(b) {
			for end > start && !utf8.RuneStart(b[end]) {
				end--
			}
			if end == start {
				_, size := utf8.DecodeRune(b[start:])
				if size < 1 {
					size = 1
				}
				end = start + size
			}
		}
		out = append(out, string(b[start:end]))
		start = end
	}
	return out
}

// ChunkText splits text into line windows. A file of at most lines is one
// chunk. An empty text is skipped. lines and overlap are used as given; the
// caller normalizes them.
func ChunkText(path, text string, lines, overlap int) []Chunk {
	all := sourceLines(text)
	if all == nil {
		return nil
	}
	if lines < 1 {
		lines = DefaultChunkLines
	}
	if overlap < 0 || overlap >= lines {
		overlap = 0
	}
	if len(all) <= lines {
		body := strings.Join(all, "\n")
		return []Chunk{{
			Path: path, Start: 1, End: len(all), Hash: chunkHash(body),
			Text: body,
		}}
	}
	step := lines - overlap
	var out []Chunk
	for start := 0; start < len(all); start += step {
		end := start + lines
		if end > len(all) {
			end = len(all)
		}
		body := strings.Join(all[start:end], "\n")
		out = append(out, Chunk{
			Path: path, Start: start + 1, End: end, Hash: chunkHash(body),
			Text: body,
		})
		if end == len(all) {
			break
		}
	}
	return out
}

// chunkHash is the content identity of one chunk.
func chunkHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// sourceLines splits text into lines. A trailing newline is not an extra
// line, so a file of 40 lines that ends in a newline stays 40 lines.
func sourceLines(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	all := strings.Split(text, "\n")
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	if len(all) == 0 {
		return nil
	}
	return all
}

// chunkSpans cuts one line window per symbol, splitting a long symbol with
// the same overlap as the file window. Line numbers stay file-absolute.
func chunkSpans(path, text string, lines, overlap int, spans []lineSpan) []Chunk {
	all := sourceLines(text)
	if all == nil {
		return nil
	}
	var out []Chunk
	for _, sp := range spans {
		start, end := sp.Start, sp.End
		if start < 1 {
			start = 1
		}
		if end > len(all) {
			end = len(all)
		}
		if start > len(all) || end < start {
			continue
		}
		piece := strings.Join(all[start-1:end], "\n")
		shift := start - 1
		for _, part := range ChunkText(path, piece, lines, overlap) {
			part.Start += shift
			part.End += shift
			out = append(out, part)
		}
	}
	return out
}
