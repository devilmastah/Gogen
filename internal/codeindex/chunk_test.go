package codeindex

import (
	"strings"
	"testing"

	"gogen/internal/treesitter"
)

func TestChunkLinesWhenTreeSitterOff(t *testing.T) {
	treesitter.Configure(false, "")
	t.Cleanup(func() { treesitter.Configure(true, "") })

	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("line\n")
	}
	text := b.String()
	got := ChunkSource("a.go", text, 40, 5, 0)
	want := ChunkText("a.go", text, 40, 5)
	if len(got) != len(want) {
		t.Fatalf("chunks = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Start != want[i].Start || got[i].End != want[i].End {
			t.Fatalf("chunk %d = %d-%d, want %d-%d", i, got[i].Start, got[i].End, want[i].Start, want[i].End)
		}
	}
	if len(got) < 2 {
		t.Fatal("expected the line window to split the file")
	}
	shared := got[0].End - got[1].Start + 1
	if shared != 5 {
		t.Fatalf("overlap = %d, want 5", shared)
	}
}

func TestFitChunkSplitsOnLineBudget(t *testing.T) {
	line := strings.Repeat("a", 10)
	c := Chunk{Path: "a.go", Start: 5, End: 7, Text: line + "\n" + line + "\n" + line}
	got := fitOne(c, 21)
	if len(got) != 2 {
		t.Fatalf("chunks = %d, want 2\n%#v", len(got), got)
	}
	if got[0].Start != 5 || got[0].End != 6 {
		t.Fatalf("first range = %d-%d, want 5-6", got[0].Start, got[0].End)
	}
	if got[1].Start != 7 || got[1].End != 7 {
		t.Fatalf("second range = %d-%d, want 7-7", got[1].Start, got[1].End)
	}
	if got[0].Text != line+"\n"+line || got[1].Text != line {
		t.Fatalf("texts = %q / %q", got[0].Text, got[1].Text)
	}
	if got[0].Hash != chunkHash(got[0].Text) {
		t.Fatal("split chunk kept the parent hash")
	}
}

func TestFitChunkSplitsLongLineOnRuneBoundary(t *testing.T) {
	c := Chunk{Path: "a.go", Start: 3, End: 3, Text: "ééé"}
	got := fitOne(c, 3)
	if len(got) != 3 {
		t.Fatalf("chunks = %d, want 3\n%#v", len(got), got)
	}
	joined := ""
	for _, piece := range got {
		if piece.Text != "é" {
			t.Fatalf("piece = %q, want é", piece.Text)
		}
		if piece.Start != 3 || piece.End != 3 {
			t.Fatalf("range = %d-%d, want 3-3", piece.Start, piece.End)
		}
		joined += piece.Text
	}
	if joined != c.Text {
		t.Fatalf("joined = %q, want %q", joined, c.Text)
	}
}

func TestEmbedTokenLimit(t *testing.T) {
	if EmbedTokenLimit(0) != DefaultEmbedTokens || EmbedTokenLimit(100) != DefaultEmbedTokens || EmbedTokenLimit(1<<20+1) != DefaultEmbedTokens {
		t.Fatalf("out of range = %d / %d / %d", EmbedTokenLimit(0), EmbedTokenLimit(100), EmbedTokenLimit(1<<20+1))
	}
	if EmbedTokenLimit(4096) != 4096 {
		t.Fatalf("4096 became %d", EmbedTokenLimit(4096))
	}
	if !((Identity{}).Same(Identity{EmbedTokens: DefaultEmbedTokens})) {
		t.Fatal("unset budget does not match the default")
	}
	if (Identity{}).Same(Identity{EmbedTokens: 4096}) {
		t.Fatal("a lower budget matched the default")
	}
}

func TestFitChunksLeavesShortText(t *testing.T) {
	c := Chunk{Path: "a.go", Start: 1, End: 1, Hash: "keep", Text: "alpha"}
	got := fitChunks([]Chunk{c}, 0)
	if len(got) != 1 || got[0].Hash != "keep" || got[0].Text != "alpha" {
		t.Fatalf("got = %#v", got)
	}
}

func fileBatches(f *fakeEmb) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if isQuery(c) {
			continue
		}
		out = append(out, append([]string(nil), c...))
	}
	return out
}
