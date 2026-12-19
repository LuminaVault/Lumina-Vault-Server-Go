package embedding

import (
	"lumina/internal/swiftstr"
	"strings"
)

// Kind is EmbeddingProviderKind. The values are Swift's raw values, which only
// appear in logs.
type Kind string

const (
	KindOpenAI        Kind = "openai"
	KindOpenRouter    Kind = "openRouter"
	KindHermesLocal   Kind = "hermesLocal"
	KindNomic         Kind = "nomic"
	KindDeterministic Kind = "deterministic"
	// KindOff turns embeddings off: no provider is called, rows are saved with
	// a NULL embedding and every search runs lexically. Go only; Swift had no
	// such kind.
	KindOff Kind = "off"
)

// makesVectors is false for the kinds whose vectors mean nothing (deterministic)
// or that make none (off): re-embed and heal have nothing to do under either.
func (k Kind) makesVectors() bool {
	return k != KindDeterministic && k != KindOff
}

// MakesVectors is makesVectors for callers outside the package.
func (k Kind) MakesVectors() bool { return k.makesVectors() }

// ParseKind is EmbeddingProviderKind(rawConfigValue:).
func ParseKind(raw string) (Kind, bool) {
	switch strings.ToLower(swiftstr.TrimWhitespacesAndNewlines(raw)) {
	case "openai":
		return KindOpenAI, true
	case "openrouter", "open_router", "open-router":
		return KindOpenRouter, true
	case "hermeslocal", "hermes_local", "hermes-local", "local", "localhermes":
		return KindHermesLocal, true
	case "nomic":
		return KindNomic, true
	case "deterministic", "dev", "stub":
		return KindDeterministic, true
	case "off", "none", "disabled":
		return KindOff, true
	}
	return "", false
}
