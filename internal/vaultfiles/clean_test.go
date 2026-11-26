package vaultfiles_test

import (
	"lumina/internal/vaultfiles"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const illegalCharacters = "path contains illegal characters"

// Go-only since the "allow spaces in vault paths" ticket: U+0020 inside a
// segment, and nothing else that looks like one.
func TestSanitizePathSpaces(t *testing.T) {
	for _, p := range []string{
		"My Note.md", "inbox/My Note.md", "My Folder/Sub Folder/My Note.md",
		"a  b.md",     // a run is kept as it is
		"My Note .md", // the space is inside the name: the extension ends it
		"a b/c d/e f.md", "日本 語.md", "caf\u00e9 au lait.md",
	} {
		got, err := vaultfiles.SanitizePath(p)
		require.NoError(t, err, "%+q", p)
		require.Equal(t, p, got, "the path is returned as it is: %+q", p)
	}
	// The whole path is still trimmed, as it always was.
	got, err := vaultfiles.SanitizePath("  My Note.md  ")
	require.NoError(t, err)
	require.Equal(t, "My Note.md", got)

	for name, p := range map[string]string{
		"a folder that ends in a space":   "inbox /a.md",
		"a folder that starts with one":   "inbox/ sub/a.md",
		"a name that starts with a space": "inbox/ a.md",
		"a name that ends in a space":     "inbox/a.md /b.md",
		"a segment of one space":          "inbox/ /a.md",
		"a tab":                           "a\tb.md",
		"a line break":                    "a\nb.md",
		"a no-break space":                "a\u00a0b.md",
		"a narrow no-break space":         "a\u202fb.md",
		"an ideographic space":            "a\u3000b.md",
		"a zero-width space":              "a\u200bb.md",
		"NUL":                             "a\x00b.md",
		"a percent sign":                  "a%20b.md",
		"a plus sign":                     "a+b.md",
		"a backslash":                     `a\b.md`,
	} {
		_, err := vaultfiles.SanitizePath(p)
		requireWireError(t, err, http.StatusBadRequest, illegalCharacters)
		_, err = vaultfiles.CleanPath(p)
		requireWireError(t, err, http.StatusBadRequest, illegalCharacters)
		_ = name
	}
	// A dot segment padded with spaces is no way around the dot segment rule.
	for _, p := range []string{"a/.. /b.md", "a/ ../b.md", "a/. /b.md", ".. /b.md"} {
		_, err := vaultfiles.SanitizePath(p)
		require.Error(t, err, "%+q", p)
	}
}

// SanitizePath never changes a path, so a path read back from vault_files
// still names its file; CleanPath is the one that normalizes.
func TestCleanPathIsNFC(t *testing.T) {
	const nfc, nfd = "inbox/caf\u00e9.md", "inbox/cafe\u0301.md"
	got, err := vaultfiles.SanitizePath(nfd)
	require.NoError(t, err)
	require.Equal(t, nfd, got)

	for _, raw := range []string{nfc, nfd, "  " + nfd + "\n"} {
		got, err := vaultfiles.CleanPath(raw)
		require.NoError(t, err, "%+q", raw)
		require.Equal(t, nfc, got, "%+q", raw)
	}
	require.True(t, vaultfiles.IsNFC(nfc))
	require.False(t, vaultfiles.IsNFC(nfd))

	for raw, want := range map[string]string{
		"日本.md":                         "日本.md",
		"My Note.md":                    "My Note.md",
		"ハ\u309a.md":                    "パ.md",       // ハ + combining handakuten, as macOS writes パ
		"\u1112\u1161\u11ab.md":         "\ud55c.md",  // Hangul jamo compose to a syllable
		"a\u0323\u0302.md":              "\u1ead.md",  // two marks, in canonical order
		"a\u0302\u0323.md":              "\u1ead.md",  // and out of it: one name
		"x.mar\u212adown":               "x.marKdown", // the Kelvin sign is K in NFC
		"\u0301x.md":                    "\u0301x.md", // a leading mark has nothing to compose with
		"notes/A\u030angstro\u0308m.md": "notes/\u00c5ngstr\u00f6m.md",
	} {
		got, err := vaultfiles.CleanPath(raw)
		require.NoError(t, err, "%+q", raw)
		require.Equal(t, want, got, "%+q", raw)
		again, err := vaultfiles.CleanPath(got)
		require.NoError(t, err)
		require.Equal(t, got, again, "idempotent: %+q", raw)
	}
	// What SanitizePath refuses, CleanPath refuses, with the same message.
	for raw, message := range map[string]string{
		"":            "path empty or too long",
		"/a.md":       "path must be relative",
		"../a.md":     "path contains illegal segment",
		"a/../b.md":   "path contains illegal segment",
		"a<b.md":      illegalCharacters,
		"a.exe":       "unsupported file extension `exe`",
		"a\u037eb.md": illegalCharacters, // the Greek question mark is ";" in NFC, and neither is a name character
	} {
		_, err := vaultfiles.CleanPath(raw)
		requireWireError(t, err, http.StatusBadRequest, message)
	}
}

func split(raw string) []string {
	return strings.FieldsFunc(raw, func(c rune) bool { return c == '/' })
}

func TestDecodeCatchAll(t *testing.T) {
	for raw, want := range map[string]string{
		"inbox/doc.md":               "inbox/doc.md",
		"inbox/My%20Note.md":         "inbox/My Note.md",
		"My%20Folder/My%20Note.md":   "My Folder/My Note.md",
		"inbox/caf%C3%A9.md":         "inbox/caf\u00e9.md",
		"inbox/caf%c3%a9.md":         "inbox/caf\u00e9.md",  // lowercase hex
		"inbox/cafe%CC%81.md":        "inbox/cafe\u0301.md", // NFD stays NFD here: CleanPath composes
		"%E6%97%A5%E6%9C%AC.md":      "日本.md",
		"日本.md":                      "日本.md",        // sent raw
		"inbox/a+b.md":               "inbox/a+b.md", // a plus is a plus; SanitizePath refuses it
		"%69nbox/doc%2Emd":           "inbox/doc.md",
		"inbox/a%2520b.md":           "inbox/a%20b.md", // decoded once, never twice
		"inbox/..%252F..%252Fdoc.md": "inbox/..%2F..%2Fdoc.md",
	} {
		got, err := vaultfiles.DecodeCatchAll(split(raw))
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
	for name, raw := range map[string]string{
		"an encoded slash":                   "inbox%2Fdoc.md",
		"encoded dots":                       "%2E%2E/doc.md",
		"encoded dots, lowercase":            "inbox/%2e%2e/doc.md",
		"one encoded dot of two":             "inbox/.%2E/doc.md",
		"an encoded dot segment":             "inbox/%2E/doc.md",
		"an encoded slash, lowercase":        "inbox%2fdoc.md",
		"traversal behind an encoded slash":  "inbox/..%2F..%2Fdoc.md",
		"only an encoded slash":              "%2F",
		"an encoded backslash":               "inbox/..%5C..%5Cdoc.md",
		"a backslash":                        `inbox/a\b.md`,
		"NUL":                                "inbox/doc.md%00.png",
		"a line feed":                        "inbox/a%0Ab.md",
		"a carriage return":                  "inbox/a%0Db.md",
		"a tab":                              "inbox/a%09b.md",
		"escape":                             "inbox/a%1Bb.md",
		"delete":                             "inbox/a%7Fb.md",
		"a C1 control":                       "inbox/a%C2%85b.md",
		"a lone percent sign":                "inbox/100%.md",
		"a short escape":                     "inbox/a%2",
		"an escape that is not hex":          "inbox/a%zzb.md",
		"an escape cut by the next":          "inbox/a%%32%46b.md",
		"not UTF-8":                          "inbox/a%FFb.md",
		"a cut sequence":                     "inbox/caf%C3.md",
		"an overlong slash":                  "inbox%C0%AFdoc.md",
		"an overlong dot":                    "%C0%AE%C0%AE/doc.md",
		"a three-byte overlong slash":        "inbox%E0%80%AFdoc.md",
		"a surrogate":                        "inbox/a%ED%A0%80b.md",
		"a replacement character sent as is": "inbox/a%EF%BF%BDb.md",
	} {
		_, err := vaultfiles.DecodeCatchAll(split(raw))
		require.Error(t, err, name)
		requireWireError(t, err, http.StatusBadRequest, illegalCharacters)
	}
}

// The whole boundary, as the routes run it: decode once, then CleanPath.
// Nothing that comes out leaves the vault's folder.
func TestCatchAllTraversal(t *testing.T) {
	clean := func(raw string) (string, error) {
		decoded, err := vaultfiles.DecodeCatchAll(split(raw))
		if err != nil {
			return "", err
		}
		return vaultfiles.CleanPath(decoded)
	}
	for raw, want := range map[string]string{
		"inbox/My%20Note.md":    "inbox/My Note.md",
		"inbox/caf%C3%A9.md":    "inbox/caf\u00e9.md",
		"inbox/cafe%CC%81.md":   "inbox/caf\u00e9.md",
		"%E6%97%A5%E6%9C%AC.md": "日本.md",
	} {
		got, err := clean(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
	for _, raw := range []string{
		"..%2Fdoc.md", "..%2F..%2Fetc%2Fpasswd.md", "inbox/..%2F..%2Fdoc.md", "inbox%2F..%2Fdoc.md",
		"%2E%2E/doc.md", "%2e%2e/%2e%2e/doc.md", "inbox/%2E%2E/doc.md", "inbox/%2E/doc.md", "%2E%2E%2Fdoc.md",
		"..%252Fdoc.md", "%252E%252E/doc.md", "%25252E%25252E%25252Fdoc.md", // encoded twice, and three times
		"..%5Cdoc.md", "..%255Cdoc.md", "%2E%2E%5Cdoc.md",
		"%2Fetc/passwd.md", "%00/doc.md", "inbox/doc.md%00", "inbox/doc%00.md",
		"%C0%AE%C0%AE/doc.md", "..%C0%AFdoc.md", "%EF%BC%8E%EF%BC%8E/doc.md", // overlong, and fullwidth dots
		"..%20/doc.md", "%20../doc.md", "inbox/%20/doc.md", "inbox%20/doc.md",
		"../doc.md", "inbox/../../doc.md", "./doc.md",
	} {
		got, err := clean(raw)
		require.Error(t, err, "%q became %q", raw, got)
	}
}

// SafeFileName is Swift's rule still: a space is not kept in a name the
// server makes up from an upload's file name.
func TestSafeFileNameStillDashesSpaces(t *testing.T) {
	require.Equal(t, "My-Note.pdf", vaultfiles.SafeFileName("My Note.pdf"))
	require.Equal(t, "a-b", vaultfiles.SafeFileName(" a  b "))
}
