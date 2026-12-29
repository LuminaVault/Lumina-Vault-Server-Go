package memorystore

import (
	"lumina/internal/swiftstr"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxExcerptCharacters is the most of one memory a model is given. A memory saved
	// by hand or by an agent fits whole; an imported document does not. It is above
	// chunkindex.DefaultMaxChars, so a normal passage stays whole too.
	MaxExcerptCharacters = 4000

	// maxExcerptWords caps the query words looked for: a pasted page counts for its first.
	maxExcerptWords = 32

	// excerptSnapBytes is how far a cut may move to land between two words.
	excerptSnapBytes = 80

	excerptMark = "…"
)

// Excerpt is the hit's text for a model prompt; see the function Excerpt. The hit keeps
// its whole Content, which is what the API returns.
func (r SearchResult) Excerpt(query string) string { return Excerpt(r.Content, query) }

// Excerpt returns text as it is when it has at most MaxExcerptCharacters. Of a longer
// one it returns the part of that length that best matches query, with "…" where text
// was left out. With no word of query in it, that is the beginning, which is also what
// the memory's embedding was made from.
//
// Characters are counted as Unicode code points here: text can be megabytes long, and
// this only has to bound it.
func Excerpt(text, query string) string {
	if len(text) <= MaxExcerptCharacters || utf8.RuneCountInString(text) <= MaxExcerptCharacters {
		return text
	}
	start := excerptStart(text, query)
	end := forward(text, start, MaxExcerptCharacters)
	if end == len(text) {
		// Too close to the end to fill the excerpt from here, so take the last part whole.
		start = back(text, end, MaxExcerptCharacters)
	}
	if start > 0 {
		if i := strings.IndexFunc(text[start:min(start+excerptSnapBytes, end)], unicode.IsSpace); i >= 0 {
			start += i
		}
	}
	if end < len(text) {
		from := max(start, end-excerptSnapBytes)
		if i := strings.LastIndexFunc(text[from:end], unicode.IsSpace); i >= 0 {
			end = from + i
		}
	}
	out := strings.TrimSpace(text[start:end])
	if start > 0 {
		out = excerptMark + out
	}
	if end < len(text) {
		out += excerptMark
	}
	return out
}

type wordMatch struct {
	word       int // index into the query's words
	at, runeAt int // where it starts in the text, in bytes and in runes
}

// excerptStart is the byte offset where the best excerpt of text begins, 0 when no word
// of query is in it. A query word weighs less the more often text repeats it, so "the"
// does not outweigh the one name that was asked about.
func excerptStart(text, query string) int {
	words := map[string]int{}
	eachWord(query, func(_, _ int, key string) bool {
		if _, ok := words[key]; !ok {
			words[key] = len(words)
		}
		return len(words) < maxExcerptWords
	})
	if len(words) == 0 {
		return 0
	}
	counts := make([]int, len(words))
	var matches []wordMatch
	eachWord(text, func(at, runeAt int, key string) bool {
		if w, ok := words[key]; ok {
			counts[w]++
			matches = append(matches, wordMatch{w, at, runeAt})
		}
		return true
	})
	if len(matches) == 0 {
		return 0
	}

	// Slide over the matches. The span is kept well under the excerpt so that what is
	// around the words comes along.
	const span = MaxExcerptCharacters * 3 / 4
	inside := make([]int, len(words))
	score, best := 0.0, 0.0
	bestFirst, bestLast := 0, 0
	first := 0
	for last, m := range matches {
		if inside[m.word]++; inside[m.word] == 1 {
			score += 1 / float64(counts[m.word])
		}
		for m.runeAt-matches[first].runeAt > span {
			w := matches[first].word
			if inside[w]--; inside[w] == 0 {
				score -= 1 / float64(counts[w])
			}
			first++
		}
		// The margin keeps float noise from moving the excerpt off the first best place.
		if score > best+1e-9 {
			best, bestFirst, bestLast = score, first, last
		}
	}
	lead := (MaxExcerptCharacters - (matches[bestLast].runeAt - matches[bestFirst].runeAt)) / 2
	return back(text, matches[bestFirst].at, lead)
}

// eachWord calls yield with every run of letters, digits and marks in s: where
// it starts in bytes and in runes, and a key under which upper and lower case, the two
// spellings of an accented letter, and a plural "s" are the same. It stops when yield
// returns false.
func eachWord(s string, yield func(at, runeAt int, key string) bool) {
	at, runeAt, runes := -1, 0, 0
	for i, r := range s {
		inWord := unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
		switch {
		case inWord && at < 0:
			at, runeAt = i, runes
		case !inWord && at >= 0:
			if !yield(at, runeAt, wordKey(s[at:i])) {
				return
			}
			at = -1
		}
		runes++
	}
	if at >= 0 {
		yield(at, runeAt, wordKey(s[at:]))
	}
}

func wordKey(word string) string {
	key := strings.ToLower(swiftstr.CanonicalKey(word))
	if len(key) > 3 {
		key = strings.TrimSuffix(key, "s")
	}
	return key
}

// forward is the offset n runes after from, or len(s).
func forward(s string, from, n int) int {
	for ; n > 0 && from < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[from:])
		from += size
	}
	return from
}

// back is the offset n runes before from, or 0.
func back(s string, from, n int) int {
	for ; n > 0 && from > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:from])
		from -= size
	}
	return from
}
