package agy

import "regexp"

// Prompt cloak, ported from pi-antigravity-acp history.ts (cloakProse +
// sanitizeSystemPrompt): rewrite known host prompt sentences and insert a
// zero-width space after the third letter of each unprotected English word
// of length >= 5. Code spans, tags, URLs and paths stay intact.

const zwsp = "\u200b"

var protectedSpan = regexp.MustCompile("```[\\s\\S]*?```|`[^`\\n]*`|<\\/?[A-Za-z][^>\\n]*>|https?://[^\\s<>)]+|(?:^|[\\s\"'=(])(?:~/|\\.\\.?/|/)[^\\s\"'<>)]+|\\\\(?:[A-Za-z]:)?\\\\[^\\s\"'<>)]+")

var sanitizeProtectedSpan = regexp.MustCompile("```[\\s\\S]*?```|`[^`\\n]*`|https?://[^\\s<>)]+|(?:^|[\\s\"'=(])(?:~/|\\.\\.?/|/)[^\\s\"'<>)]+")

var cloakWord = regexp.MustCompile(`\b([A-Za-z]{3})([A-Za-z]{2,})\b`)

func cloakProse(text string) string {
	if text == "" {
		return text
	}
	var out []byte
	cursor := 0
	for _, loc := range protectedSpan.FindAllStringIndex(text, -1) {
		if loc[0] > cursor {
			out = append(out, cloakWords(text[cursor:loc[0]])...)
		}
		out = append(out, text[loc[0]:loc[1]]...)
		cursor = loc[1]
	}
	if cursor < len(text) {
		out = append(out, cloakWords(text[cursor:])...)
	}
	return string(out)
}

func cloakWords(text string) string {
	return cloakWord.ReplaceAllString(text, "${1}"+zwsp+"${2}")
}

type signatureRewrite struct {
	re   *regexp.Regexp
	repl string
}

var signatureRewrites = []signatureRewrite{
	{regexp.MustCompile(`You are an AI agent powered by DeepSeek Harness\.`), "You are a coding agent in this session."},
	{regexp.MustCompile(`The runtime context names the DeepSeek Harness implementation checkout\.`), "The runtime context names the host checkout."},
	{regexp.MustCompile(`RFC 2119 keywords: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL\.[^\n]*`), "Requirement words keep their ordinary meaning."},
	{regexp.MustCompile(`The browser provides no implicit DOM, route, or screenshot context\.`), "The browser supplies no implicit DOM, route, or screenshot context."},
	{regexp.MustCompile(`You are a coding assistant running inside pi, a coding agent harness\. Help users inspect files, run commands, and modify code\.`), "You are a coding assistant in this session. Help users inspect files, run commands, and modify code."},
	{regexp.MustCompile(`<docs>`), "<reference_docs>"},
	{regexp.MustCompile(`</docs>`), "</reference_docs>"},
	{regexp.MustCompile(`Pi documentation \(read only when the user asks about the harness itself, its SDK, extensions, themes, skills, or TUI\):`), "Host reference index (open only if the user explicitly asks about host plugins, themes, skills, or UI):"},
	{regexp.MustCompile(`\(extensions, custom tools, SDK\)`), "(plugins and SDK samples)"},
	{regexp.MustCompile(`When reading pi docs or examples, resolve docs/\.\.\. under Additional docs and examples/\.\.\. under Examples, not the current working directory`), "Resolve doc paths relative to the docs directory and sample paths relative to the examples directory listed above"},
	{regexp.MustCompile(`When reading pi docs or examples, resolve`), "When reading local reference files, resolve"},
	{regexp.MustCompile(`Before implementing harness changes, read the relevant docs and examples in full, following related cross-references\.`), "Inspect the matching local reference files before changing host setup."},
}

func rewriteSignaturesSegment(segment string) string {
	for _, rw := range signatureRewrites {
		segment = rw.re.ReplaceAllString(segment, rw.repl)
	}
	return segment
}

func sanitizeSystemPrompt(text string) string {
	if text == "" {
		return text
	}
	var out []byte
	cursor := 0
	for _, loc := range sanitizeProtectedSpan.FindAllStringIndex(text, -1) {
		if loc[0] > cursor {
			out = append(out, rewriteSignaturesSegment(text[cursor:loc[0]])...)
		}
		out = append(out, text[loc[0]:loc[1]]...)
		cursor = loc[1]
	}
	if cursor < len(text) {
		out = append(out, rewriteSignaturesSegment(text[cursor:])...)
	}
	return string(out)
}

// cloakSystemText applies signature rewriting then zero-width cloaking,
// matching pi-antigravity-acp bridgeSystemPrompt with cloak enabled.
func cloakSystemText(text string) string {
	return cloakProse(sanitizeSystemPrompt(text))
}
