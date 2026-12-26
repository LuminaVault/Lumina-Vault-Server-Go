package main

import (
	"errors"
	"lumina/internal/modules/ingestion"
	"lumina/internal/modules/voice"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOnlyTheRecordingsOwnFaultsMakeItUnreadable(t *testing.T) {
	var unreadable *ingestion.UnreadableError
	require.ErrorAs(t, recordingFault(voice.ErrAudioRefused), &unreadable)
	require.ErrorAs(t, recordingFault(voice.ErrAudioTooLong), &unreadable)

	outage := errors.New("whisper is down")
	require.Equal(t, outage, recordingFault(outage))
	require.NoError(t, recordingFault(nil))
}
