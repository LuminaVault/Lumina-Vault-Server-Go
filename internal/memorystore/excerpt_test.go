package memorystore

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const filler = "The quarterly report lists what the team did and what it plans. "

func assertExcerpt(t *testing.T, text, got string) {
	t.Helper()
	assert.LessOrEqual(t, utf8.RuneCountInString(got), MaxExcerptCharacters+2, "the text and two marks")
	assert.True(t, utf8.ValidString(got))
	assert.Contains(t, text, strings.TrimSuffix(strings.TrimPrefix(got, excerptMark), excerptMark), "one unbroken part of the text")
}

func TestExcerptKeepsAShortTextAsItIs(t *testing.T) {
	for _, text := range []string{"", "  likes tea \n", strings.Repeat("a", MaxExcerptCharacters), strings.Repeat("é", MaxExcerptCharacters)} {
		assert.Equal(t, text, Excerpt(text, "tea"))
	}
}

func TestExcerptIsThePartAroundTheWordsAskedAbout(t *testing.T) {
	needle := "Marcus keeps the zebralamp in the blue cupboard."
	for name, text := range map[string]string{
		"beginning": needle + " " + strings.Repeat(filler, 2000),
		"middle":    strings.Repeat(filler, 1000) + needle + " " + strings.Repeat(filler, 1000),
		"end":       strings.Repeat(filler, 2000) + needle,
	} {
		t.Run(name, func(t *testing.T) {
			got := Excerpt(text, "What does the report say about the ZEBRALAMPS?")
			assertExcerpt(t, text, got)
			assert.Contains(t, got, needle)
			assert.Greater(t, utf8.RuneCountInString(got), MaxExcerptCharacters-2*excerptSnapBytes, "the room is used")
			assert.Equal(t, name != "beginning", strings.HasPrefix(got, excerptMark))
			assert.Equal(t, name != "end", strings.HasSuffix(got, excerptMark))
		})
	}
}

func TestExcerptPrefersThePlaceWithMoreOfTheWords(t *testing.T) {
	text := strings.Repeat(filler, 200) + "Lisbon was sunny. " + strings.Repeat(filler, 200) +
		"The Lisbon budget is 900 euros. " + strings.Repeat(filler, 200)
	assert.Contains(t, Excerpt(text, "budget for Lisbon"), "The Lisbon budget is 900 euros.")
}

func TestExcerptWithoutAMatchIsTheBeginning(t *testing.T) {
	text := "Opening line. " + strings.Repeat(filler, 500)
	for _, query := range []string{"", "?!", "giraffe"} {
		got := Excerpt(text, query)
		assertExcerpt(t, text, got)
		assert.True(t, strings.HasPrefix(got, "Opening line."), query)
		assert.True(t, strings.HasSuffix(got, excerptMark))
	}
}

// An export can be one line with no spaces, and lower-casing can change a letter's length.
func TestExcerptCutsAnyTextBetweenLetters(t *testing.T) {
	for name, text := range map[string]string{
		"no spaces":  strings.Repeat("ab12", 5000),
		"wide":       strings.Repeat("日本語のメモ", 3000),
		"case folds": strings.Repeat("İİİ ", 3000) + "zebralamp" + strings.Repeat(" İİİ", 3000),
	} {
		t.Run(name, func(t *testing.T) {
			got := Excerpt(text, "zebralamp")
			assertExcerpt(t, text, got)
			assert.Equal(t, strings.Contains(text, "zebralamp"), strings.Contains(got, "zebralamp"))
		})
	}
}

func TestExcerptMatchesBothSpellingsOfAnAccent(t *testing.T) {
	text := strings.Repeat(filler, 500) + "O cafe\u0301 fica em Alfama. " + strings.Repeat(filler, 500)
	assert.Contains(t, Excerpt(text, "caf\u00e9"), "fica em Alfama")
}

func TestExcerptOfAHitLeavesTheHitWhole(t *testing.T) {
	hit := SearchResult{Content: strings.Repeat(filler, 500)}
	require.Less(t, len(hit.Excerpt("report")), len(hit.Content))
	assert.Len(t, hit.Content, 500*len(filler))
}

// Twenty hits of several megabytes each have to stay well inside a request.
func TestExcerptIsQuickOnAHugeText(t *testing.T) {
	text := strings.Repeat(filler, 80_000) + "zebralamp"
	started := time.Now()
	assert.Contains(t, Excerpt(text, "what is the zebralamp report"), "zebralamp")
	assert.Less(t, time.Since(started), 5*time.Second)
}
