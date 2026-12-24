package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// BotAPIClient adapts tgbotapi.BotAPI to TelegramClient. It reuses the raw
// MakeRequest path so forum-topic threading works (same pattern as
// internal/bot/telegram.go's sendMessageInThread).
type BotAPIClient struct {
	API *tgbotapi.BotAPI
}

// SendMessage sends `text` to `chatID` in `threadID`, returning the Telegram
// message_id. A 429 is surfaced as *RateLimitError with the server's
// retry_after.
func (c *BotAPIClient) SendMessage(ctx context.Context, chatID int64, threadID int, text string) (int64, error) {
	params := tgbotapi.Params{}
	params.AddNonZero64("chat_id", chatID)
	params.AddNonEmpty("text", text)
	if threadID != 0 {
		params.AddNonZero("message_thread_id", threadID)
	}

	resp, err := c.API.MakeRequest("sendMessage", params)
	if err != nil {
		var tgErr *tgbotapi.Error
		if errors.As(err, &tgErr) && tgErr.Code == 429 {
			return 0, &RateLimitError{RetryAfter: time.Duration(tgErr.RetryAfter) * time.Second}
		}
		return 0, err
	}
	if !resp.Ok {
		if resp.ErrorCode == 429 && resp.Parameters != nil {
			return 0, &RateLimitError{RetryAfter: time.Duration(resp.Parameters.RetryAfter) * time.Second}
		}
		return 0, fmt.Errorf("telegram: %s", resp.Description)
	}

	var msg tgbotapi.Message
	if err := json.Unmarshal(resp.Result, &msg); err != nil {
		return 0, fmt.Errorf("decode message: %w", err)
	}
	return int64(msg.MessageID), nil
}

// SendMessageWithKeyboard sends a message carrying the inline keyboard built
// from channel-neutral buttons (MAQ-445). Callback and URL buttons share the
// renderer; rows are chunked two-per-row so the thumb-sized operator verbs
// stay readable on a phone. 429 handling mirrors SendMessage.
func (c *BotAPIClient) SendMessageWithKeyboard(ctx context.Context, chatID int64, threadID int, text string, buttons []InlineButton) (int64, error) {
	var rows [][]tgbotapi.InlineKeyboardButton
	for i := 0; i < len(buttons); i += 2 {
		row := make([]tgbotapi.InlineKeyboardButton, 0, 2)
		for j := i; j < i+2 && j < len(buttons); j++ {
			b := buttons[j]
			if b.URL != "" {
				row = append(row, tgbotapi.NewInlineKeyboardButtonURL(b.Text, b.URL))
			} else {
				row = append(row, tgbotapi.NewInlineKeyboardButtonData(b.Text, b.CallbackData))
			}
		}
		rows = append(rows, row)
	}
	kbJSON, err := json.Marshal(tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows})
	if err != nil {
		return 0, fmt.Errorf("encode keyboard: %w", err)
	}

	params := tgbotapi.Params{}
	params.AddNonZero64("chat_id", chatID)
	params.AddNonEmpty("text", text)
	if threadID != 0 {
		params.AddNonZero("message_thread_id", threadID)
	}
	params["reply_markup"] = string(kbJSON)

	resp, err := c.API.MakeRequest("sendMessage", params)
	if err != nil {
		var tgErr *tgbotapi.Error
		if errors.As(err, &tgErr) && tgErr.Code == 429 {
			return 0, &RateLimitError{RetryAfter: time.Duration(tgErr.RetryAfter) * time.Second}
		}
		return 0, err
	}
	if !resp.Ok {
		if resp.ErrorCode == 429 && resp.Parameters != nil {
			return 0, &RateLimitError{RetryAfter: time.Duration(resp.Parameters.RetryAfter) * time.Second}
		}
		return 0, fmt.Errorf("telegram: %s", resp.Description)
	}

	var msg tgbotapi.Message
	if err := json.Unmarshal(resp.Result, &msg); err != nil {
		return 0, fmt.Errorf("decode message: %w", err)
	}
	return int64(msg.MessageID), nil
}
