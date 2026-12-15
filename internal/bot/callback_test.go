package bot

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// newCallbackTestBot wires a Bot to a fake Telegram API and returns the
// callback texts the fake received.
func newCallbackTestBot(t *testing.T) (*Bot, *[]string) {
	t.Helper()

	var gotTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var result any = true
		if method == "getMe" {
			result = map[string]any{"id": 42, "is_bot": true, "first_name": "testbot", "username": "testbot"}
		} else if method == "answerCallbackQuery" {
			_ = r.ParseForm()
			gotTexts = append(gotTexts, r.FormValue("text"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	t.Cleanup(srv.Close)

	api, err := tgbotapi.NewBotAPIWithClient("test", srv.URL+"/bot%s/%s", srv.Client())
	if err != nil {
		t.Fatalf("fake bot api: %v", err)
	}
	return &Bot{api: api}, &gotTexts
}

func TestAnswerCallbackTruncatesLongToast(t *testing.T) {
	b, gotTexts := newCallbackTestBot(t)

	full := strings.Repeat("é", 600)
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	b.answerCallback("callback-1", full)

	if len(*gotTexts) != 1 {
		t.Fatalf("Request calls = %d, want exactly 1", len(*gotTexts))
	}
	toast := (*gotTexts)[0]
	if got := utf8.RuneCountInString(toast); got > 180 {
		t.Errorf("toast rune count = %d, want <= 180", got)
	}
	if !strings.HasSuffix(toast, "…") {
		t.Errorf("toast %q should end with an ellipsis", toast)
	}
	if got, want := toast, strings.Repeat("é", 179)+"…"; got != want {
		t.Errorf("toast = %q, want %q", got, want)
	}
	if n := len([]rune(toast)); n > 200 {
		t.Errorf("toast char count = %d, want <= 200", n)
	}

	logged := logs.String()
	if !strings.Contains(logged, full) {
		t.Error("log should contain the full untruncated text")
	}
	if !strings.Contains(logged, "callback-1") {
		t.Error("log should identify the callback id")
	}
}

func TestAnswerCallbackTruncatesEmojiToastByUTF16Units(t *testing.T) {
	b, gotTexts := newCallbackTestBot(t)

	full := strings.Repeat("🙂", 600)
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	b.answerCallback("callback-emoji", full)

	if len(*gotTexts) != 1 {
		t.Fatalf("Request calls = %d, want exactly 1", len(*gotTexts))
	}
	toast := (*gotTexts)[0]
	if got := callbackToastUTF16Len(toast); got > 180 {
		t.Errorf("toast UTF-16 units = %d, want <= 180", got)
	}
	if !strings.HasSuffix(toast, "…") {
		t.Errorf("toast %q should end with an ellipsis", toast)
	}
	if got, want := toast, strings.Repeat("🙂", 89)+"…"; got != want {
		t.Errorf("toast = %q, want %q", got, want)
	}
	if !strings.Contains(logs.String(), full) {
		t.Error("log should contain the full untruncated text")
	}
}

func TestAnswerCallbackShortToastUnchanged(t *testing.T) {
	b, gotTexts := newCallbackTestBot(t)

	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	short := []string{"Approved", "Rejected", "Revise: send your feedback in this topic."}
	for _, text := range short {
		b.answerCallback("callback-short", text)
	}

	if len(*gotTexts) != len(short) {
		t.Fatalf("Request calls = %d, want %d", len(*gotTexts), len(short))
	}
	for i, text := range short {
		if got := (*gotTexts)[i]; got != text {
			t.Errorf("short toast %d = %q, want byte-identical %q", i, got, text)
		}
	}
	if logs.Len() != 0 {
		t.Errorf("short toasts must not log, got %q", logs.String())
	}
}
