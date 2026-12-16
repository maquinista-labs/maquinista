package bot

import (
	"log"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// handleDashboard handles the /dashboard command. Since MAQ-89 the UI is a
// standalone Deployment on brisakube, so this no longer starts a local
// server or a Cloudflare Quick Tunnel: it simply opens the configured public
// URL (MAQUINISTA_DASHBOARD_URL).
func (b *Bot) handleDashboard(msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	threadID := getThreadID(msg)

	url := ""
	if b.config != nil {
		url = b.config.Dashboard.PublicURL
	}
	if url == "" {
		b.reply(chatID, threadID,
			"Dashboard URL is not configured. Set MAQUINISTA_DASHBOARD_URL on the orchestrator host.")
		return
	}

	b.replyWithURLButton(chatID, threadID, "Dashboard: "+url, url)
}

// replyWithURLButton sends a message with an inline [Open] URL button.
func (b *Bot) replyWithURLButton(chatID int64, threadID int, text, url string) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("Open", url),
		),
	)
	if _, err := b.sendMessageWithKeyboard(chatID, threadID, text, keyboard); err != nil {
		log.Printf("dashboard_commands: send url button: %v", err)
	}
}
