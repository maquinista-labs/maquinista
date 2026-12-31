package render

import (
	"strings"
	"testing"
)

func TestFormatChatText_ConvertsExpandableQuotes(t *testing.T) {
	cases := []string{
		ExpQuoteStart + "Let me explore the repo." + ExpQuoteEnd,
		"EXPQUOTE_STARTLet me explore the repo.EXPQUOTE_END",
	}
	for _, in := range cases {
		got := FormatChatText(in)
		if strings.Contains(got, "EXPQUOTE_START") || strings.Contains(got, "EXPQUOTE_END") || strings.Contains(got, "\x02") {
			t.Errorf("FormatChatText(%q) leaked marker: %q", in, got)
		}
		if !strings.Contains(got, "Let me explore the repo.") {
			t.Errorf("FormatChatText(%q) dropped inner text: %q", in, got)
		}
		if !strings.HasPrefix(got, "> ") {
			t.Errorf("FormatChatText(%q) = %q, want blockquote", in, got)
		}
	}
}

func TestStripExpQuoteMarkers_PreservesInlineText(t *testing.T) {
	in := "Hello " + ExpQuoteStart + "quoted" + ExpQuoteEnd + " world"
	got := StripExpQuoteMarkers(in)
	if got != "Hello quoted world" {
		t.Errorf("StripExpQuoteMarkers = %q", got)
	}
}

func TestFormatChatText_PlainTextUnchanged(t *testing.T) {
	in := "plain **markdown** text"
	if got := FormatChatText(in); got != in {
		t.Errorf("FormatChatText(%q) = %q", in, got)
	}
}

func TestFormatChatThinking_NoMarkers(t *testing.T) {
	got := FormatChatThinking("pondering...")
	if !strings.Contains(got, "pondering...") {
		t.Errorf("missing thinking text: %q", got)
	}
	if !strings.Contains(got, "Thinking") || !strings.HasPrefix(got, "> ") {
		t.Errorf("thinking should be a quoted block: %q", got)
	}
	if strings.Contains(got, "EXPQUOTE_START") || strings.Contains(got, "EXPQUOTE_END") {
		t.Errorf("thinking leaked EXPQUOTE markers: %q", got)
	}
}
