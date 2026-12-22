package dispatcher

import (
	"context"
	"testing"
)

type keyboardMock struct {
	texts   []string
	buttons [][]InlineButton
}

func (m *keyboardMock) SendMessage(_ context.Context, _ int64, _ int, text string) (int64, error) {
	m.texts = append(m.texts, text)
	return 1, nil
}

func (m *keyboardMock) SendMessageWithKeyboard(_ context.Context, _ int64, _ int, text string, buttons []InlineButton) (int64, error) {
	m.texts = append(m.texts, text)
	m.buttons = append(m.buttons, buttons)
	return 2, nil
}

type textOnlyMock struct {
	texts []string
}

func (m *textOnlyMock) SendMessage(_ context.Context, _ int64, _ int, text string) (int64, error) {
	m.texts = append(m.texts, text)
	return 3, nil
}

func TestRenderContentProjectsOperatorKeyboard(t *testing.T) {
	raw := []byte(`{
		"type":"text",
		"text":"needs a human decision",
		"buttons":[
			{"text":"Approve","callback_data":"opact:approve:task-1:p"},
			{"text":"Linear","url":"https://linear.test/MAQ-1"}
		]
	}`)
	text, buttons := renderContent(raw)
	if text != "needs a human decision" {
		t.Fatalf("text = %q", text)
	}
	if len(buttons) != 2 {
		t.Fatalf("buttons = %v; want 2", buttons)
	}
	if buttons[0].Text != "Approve" || buttons[0].CallbackData != "opact:approve:task-1:p" || buttons[0].URL != "" {
		t.Errorf("callback button = %+v", buttons[0])
	}
	if buttons[1].Text != "Linear" || buttons[1].URL != "https://linear.test/MAQ-1" || buttons[1].CallbackData != "" {
		t.Errorf("url button = %+v", buttons[1])
	}
}

func TestRenderContentPrefersButtonsAndFallsBackToInlineKeyboard(t *testing.T) {
	text, buttons := renderContent([]byte(`{
		"text":"plain",
		"inline_keyboard":[{"text":"Resolve","callback_data":"opact:resolve:task-2:c"}]
	}`))
	if text != "plain" || len(buttons) != 1 || buttons[0].CallbackData != "opact:resolve:task-2:c" {
		t.Fatalf("inline_keyboard projection = %q %+v", text, buttons)
	}

	text, buttons = renderContent([]byte(`{"parts":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`))
	if text != "a\nb" || len(buttons) != 0 {
		t.Fatalf("parts projection = %q %+v", text, buttons)
	}
}

func TestSendMessageWithButtonsUsesKeyboardSeamAndFallsBack(t *testing.T) {
	ctx := context.Background()
	buttons := []InlineButton{
		{Text: "Approve", CallbackData: "opact:approve:task-1:p"},
		{Text: "Ticket", URL: "https://linear.test/MAQ-1"},
	}

	km := &keyboardMock{}
	id, err := sendMessageWithButtons(ctx, km, -1001, 42, "card", buttons)
	if err != nil || id != 2 {
		t.Fatalf("keyboard send = (%d, %v); want (2, nil)", id, err)
	}
	if len(km.buttons) != 1 || len(km.buttons[0]) != 2 || km.buttons[0][0].CallbackData != "opact:approve:task-1:p" {
		t.Fatalf("keyboard buttons = %+v", km.buttons)
	}

	// A text-only client still receives the message text; buttons degrade.
	tm := &textOnlyMock{}
	id, err = sendMessageWithButtons(ctx, tm, -1001, 42, "card", buttons)
	if err != nil || id != 3 {
		t.Fatalf("fallback send = (%d, %v); want (3, nil)", id, err)
	}
	if len(tm.texts) != 1 || tm.texts[0] != "card" {
		t.Fatalf("fallback texts = %v", tm.texts)
	}

	// No buttons uses the plain text path even when the client supports keyboards.
	km2 := &keyboardMock{}
	if _, err := sendMessageWithButtons(ctx, km2, -1001, 42, "plain", nil); err != nil {
		t.Fatalf("plain send: %v", err)
	}
	if len(km2.buttons) != 0 || len(km2.texts) != 1 {
		t.Fatalf("plain send = texts=%v buttons=%v; want text-only", km2.texts, km2.buttons)
	}
}
