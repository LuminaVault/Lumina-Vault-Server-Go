package pdftext

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return data
}

func TestExtractReadsTheWordsOfAPDF(t *testing.T) {
	text, truncated, err := Extract(context.Background(), fixture(t, "text.pdf"), 1000)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Contains(t, text, "Invoice 4417 for Marisol Vega")
	require.Contains(t, text, "Açúcar, coração, naïve café.")
}

func TestExtractStopsAtTheCharacterLimitAndSaysSo(t *testing.T) {
	text, truncated, err := Extract(context.Background(), fixture(t, "text.pdf"), 12)
	require.NoError(t, err)
	require.True(t, truncated)
	require.Equal(t, "Invoice 4417", text)
}

// A scan or a drawing is a valid PDF with no words. That is not an error here: the
// caller decides what to tell the user.
func TestExtractReturnsNothingForAPageWithoutText(t *testing.T) {
	text, truncated, err := Extract(context.Background(), fixture(t, "notext.pdf"), 1000)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Empty(t, text)
}

func TestExtractRefusesADamagedPDF(t *testing.T) {
	_, _, err := Extract(context.Background(), []byte("%PDF-1.7\nand then nothing"), 1000)
	require.ErrorIs(t, err, ErrUnreadable)
}

// Starting pdfium takes over a second and 300 MB. Not for something that is no PDF.
func TestExtractRefusesWhatIsNotAPDFWithoutStartingTheEngine(t *testing.T) {
	started := time.Now()
	_, _, err := Extract(context.Background(), []byte("not a pdf"), 1000)
	require.ErrorIs(t, err, ErrUnreadable)
	require.Less(t, time.Since(started), time.Second)
}

// The deadline passes while the engine is starting; main_test.go checks nothing leaks.
func TestExtractStopsWhenTheCallerGivesUpHalfway(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := Extract(ctx, fixture(t, "text.pdf"), 1000)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
