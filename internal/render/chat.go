package render

import (
	"regexp"
	"strings"
)

// reChatExpQuote matches an expandable-quote pair in either the sentinel form
// used by FormatThinking (\x02EXPQUOTE_START\x02...\x02EXPQUOTE_END\x02) or the
// bare literal form agents sometimes type (EXPQUOTE_START...EXPQUOTE_END).
var reChatExpQuote = regexp.MustCompile(`(?:\x02)?EXPQUOTE_START(?:\x02)?([\s\S]*?)(?:\x02)?EXPQUOTE_END(?:\x02)?`)

// stripStrayExpQuoteMarkers removes unmatched sentinel/literal markers left
// after complete pairs have been handled.
func stripStrayExpQuoteMarkers(text string) string {
	// Sentinel tokens first so the bare literal replace does not leave the
	// surrounding \x02 bytes behind.
	text = strings.ReplaceAll(text, ExpQuoteStart, "")
	text = strings.ReplaceAll(text, ExpQuoteEnd, "")
	text = strings.ReplaceAll(text, "\x02EXPQUOTE_START", "")
	text = strings.ReplaceAll(text, "\x02EXPQUOTE_END", "")
	text = strings.ReplaceAll(text, "EXPQUOTE_START", "")
	text = strings.ReplaceAll(text, "EXPQUOTE_END", "")
	return text
}

// StripExpQuoteMarkers removes expandable-quote markers while preserving the
// inner text. Used by non-Telegram surfaces (dashboard feed excerpts, chat
// bubbles) that render plain markdown and must never show the sentinels.
func StripExpQuoteMarkers(text string) string {
	out := reChatExpQuote.ReplaceAllString(text, "$1")
	return stripStrayExpQuoteMarkers(out)
}

func quoteMarkdownLines(text string) string {
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = "> " + lines[i]
	}
	return strings.Join(lines, "\n")
}

// FormatChatText prepares agent text for the chat/markdown sink. Expandable
// quote pairs become ordinary markdown blockquotes, and any stray markers are
// stripped. Text without markers is returned unchanged.
func FormatChatText(text string) string {
	if !strings.Contains(text, "EXPQUOTE_") {
		return text
	}
	matches := reChatExpQuote.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return stripStrayExpQuoteMarkers(text)
	}

	var b strings.Builder
	last := 0
	for _, m := range matches {
		if m[0] > last {
			b.WriteString(text[last:m[0]])
		}
		inner := strings.TrimSpace(text[m[2]:m[3]])
		if inner != "" {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			b.WriteString(quoteMarkdownLines(inner))
			b.WriteString("\n")
		}
		last = m[1]
	}
	if last < len(text) {
		b.WriteString(text[last:])
	}
	return stripStrayExpQuoteMarkers(strings.TrimRight(b.String(), "\n"))
}

// FormatChatThinking formats a thinking block for chat: truncated to 500
// characters and wrapped in a markdown blockquote with a stable thinking
// header that ConversationView renders as a collapsible block.
func FormatChatThinking(text string) string {
	clean := StripExpQuoteMarkers(text)
	runes := []rune(clean)
	if len(runes) > 500 {
		clean = string(runes[:500]) + "..."
	}
	return "> 💭 **Thinking**\n" + quoteMarkdownLines(clean)
}
