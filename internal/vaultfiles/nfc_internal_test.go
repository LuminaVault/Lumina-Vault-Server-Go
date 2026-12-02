package vaultfiles

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

// NFC never turns a name SanitizePath accepts into one it refuses: no allowed
// rune has a refused rune in its NFC form, and no refused rune is the
// composition of allowed ones. So CleanPath fails exactly when SanitizePath
// does, with the same message, which is what lets upload check the path once
// in the form sent (files.go) and NFCPath never need its fallback.
func TestNFCKeepsTheSegmentRule(t *testing.T) {
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		s := string(r)
		if !notAllowedInSegment(r) {
			n := norm.NFC.String(s)
			require.Equal(t, -1, strings.IndexFunc(n, notAllowedInSegment), "U+%04X composes to a refused rune", r)
			require.False(t, !strings.ContainsAny(s, `/\.`) && strings.ContainsAny(n, `/\.`), "U+%04X", r)
			continue
		}
		if d := norm.NFD.String(s); d != s {
			require.GreaterOrEqual(t, strings.IndexFunc(d, notAllowedInSegment), 0,
				"refused U+%04X decomposes to allowed runes only", r)
		}
	}
}
