// Package vectorindex builds the Qdrant collection searched by the semantic_search reasoning tool: passages of
// public transcripts (paragraph windows) and of lessons marked up by archive-stt (segments cut by meaning),
// embedded with the ai-trns embedding service. See docs/vector-index.md.
package vectorindex

import (
	"strings"
)

// Chunk sizes in words. bge-m3 takes at most 1024 tokens per input; 450 words stay below that for the archive's
// languages, and a chunk the service still rejects is cut in two (see embedChunks).
const (
	DefaultTargetWords = 300
	DefaultMaxWords    = 450
	TailWords          = 60 // a last window shorter than this joins the one before when they fit in max
)

// Chunk is one passage to embed: whole paragraphs p_start..p_end of a document (a paragraph longer than max is
// cut by words into parts of one paragraph number).
type Chunk struct {
	Text   string
	Words  int
	PStart int
	PEnd   int
}

type piece struct {
	text  string
	words int
	p     int
}

// Paragraphs splits doc2text output into its non-empty lines.
func Paragraphs(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func wordCount(s string) int {
	return len(strings.Fields(s))
}

// splitWords cuts a long paragraph into equal parts of at most target words.
func splitWords(text string, p, target int) []piece {
	ws := strings.Fields(text)
	parts := (len(ws) + target - 1) / target
	var out []piece
	for i := 0; i < parts; i++ {
		a, b := i*len(ws)/parts, (i+1)*len(ws)/parts
		out = append(out, piece{strings.Join(ws[a:b], " "), b - a, p})
	}
	return out
}

// ParagraphChunks packs paragraphs into windows of about target words: the whole document when it fits in max,
// else windows of whole paragraphs, the next starting with the last paragraph of the one before when the two fit in
// target; a paragraph over max is cut by words; a tail under TailWords joins the window before when they fit in
// max. The same rules as archive-stt's segments, for documents without markup.
func ParagraphChunks(paras []string, target, max int) []Chunk {
	var ps []piece
	total := 0
	for i, text := range paras {
		n := wordCount(text)
		if n == 0 {
			continue
		}
		if n > max {
			ps = append(ps, splitWords(text, i, target)...)
		} else {
			ps = append(ps, piece{text, n, i})
		}
		total += n
	}
	if len(ps) == 0 {
		return nil
	}
	if total <= max {
		return []Chunk{chunkOf(ps)}
	}
	var ranges [][2]int
	for a := 0; a < len(ps); {
		b, sum := a, 0
		for b < len(ps) && (b == a || sum+ps[b].words <= target) {
			sum += ps[b].words
			b++
		}
		ranges = append(ranges, [2]int{a, b})
		if b >= len(ps) {
			break
		}
		if b-1 > a && ps[b-1].words+ps[b].words <= target {
			a = b - 1
		} else {
			a = b
		}
	}
	if n := len(ranges); n >= 2 {
		last, prev := ranges[n-1], ranges[n-2]
		if words(ps[last[0]:last[1]]) < TailWords && words(ps[prev[0]:last[1]]) <= max {
			ranges = append(ranges[:n-2], [2]int{prev[0], last[1]})
		}
	}
	out := make([]Chunk, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, chunkOf(ps[r[0]:r[1]]))
	}
	return out
}

func words(ps []piece) int {
	n := 0
	for _, p := range ps {
		n += p.words
	}
	return n
}

func chunkOf(ps []piece) Chunk {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = p.text
	}
	return Chunk{Text: strings.Join(lines, "\n"), Words: words(ps), PStart: ps[0].p, PEnd: ps[len(ps)-1].p}
}

// halves cuts a chunk the embedding service rejected as too long in two by lines, or by words if it is one line.
func halves(c Chunk) (Chunk, Chunk) {
	lines := strings.Split(c.Text, "\n")
	var a, b string
	if len(lines) > 1 {
		mid, sum, half := 0, 0, c.Words/2
		for mid < len(lines)-1 && sum+wordCount(lines[mid]) <= half {
			sum += wordCount(lines[mid])
			mid++
		}
		if mid == 0 {
			mid = 1
		}
		a, b = strings.Join(lines[:mid], "\n"), strings.Join(lines[mid:], "\n")
	} else {
		ws := strings.Fields(c.Text)
		a, b = strings.Join(ws[:len(ws)/2], " "), strings.Join(ws[len(ws)/2:], " ")
	}
	return Chunk{a, wordCount(a), c.PStart, c.PEnd}, Chunk{b, wordCount(b), c.PStart, c.PEnd}
}
