package githubsync

// SetSanitizePath puts another name rule behind Classify and returns the call
// that puts the real one back. Tests of HeldRules use it to be the server a
// held list came from.
func SetSanitizePath(fn func(string) (string, error)) (restore func()) {
	old := sanitizePath
	sanitizePath = fn
	return func() { sanitizePath = old }
}
