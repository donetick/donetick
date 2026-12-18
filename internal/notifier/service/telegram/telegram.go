package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"donetick.com/core/config"
	chModel "donetick.com/core/internal/chore/model"
	nModel "donetick.com/core/internal/notifier/model"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type TelegramNotifier struct {
	token       string
	apiEndpoint string
	mu          sync.Mutex
	bot         *tgbotapi.BotAPI
}

func NewTelegramNotifier(config *config.Config) *TelegramNotifier {
	if config.Telegram.Token == "" {
		return nil
	}
	tn := &TelegramNotifier{token: config.Telegram.Token, apiEndpoint: tgbotapi.APIEndpoint}
	if _, err := tn.getBot(); err != nil {
		logging.DefaultLogger().Error("Error creating Telegram bot, will retry on the next message: ", err)
	}
	return tn
}

// getBot connects on first use, so a failed connection at startup is retried
// with the next message instead of disabling Telegram until a restart.
func (tn *TelegramNotifier) getBot() (*tgbotapi.BotAPI, error) {
	tn.mu.Lock()
	defer tn.mu.Unlock()
	if tn.bot == nil {
		bot, err := tgbotapi.NewBotAPIWithAPIEndpoint(tn.token, tn.apiEndpoint)
		if err != nil {
			return nil, tn.redact(err)
		}
		tn.bot = bot
	}
	return tn.bot, nil
}

// redact removes the bot token from client errors, which include the request
// URL with the token in its path.
func (tn *TelegramNotifier) redact(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), tn.token, "<redacted>"))
}

func (tn *TelegramNotifier) SendChoreCompletion(c context.Context, chore *chModel.Chore, user *uModel.User) {

	log := logging.FromContext(c)
	if tn == nil {
		log.Error("Telegram bot is not initialized, Skipping sending message")
		return
	}
	bot, err := tn.getBot()
	if err != nil {
		log.Error("Error connecting to Telegram: ", err)
		return
	}

	targets := []int64{}
	if user.ChatID != 0 {
		targets = append(targets, user.ChatID)
	}
	if chore.NotificationMetadataV2.CircleGroup && chore.NotificationMetadataV2.CircleGroupID != nil {
		// attempt to parse it:

		if *chore.NotificationMetadataV2.CircleGroupID != 0 {
			targets = append(targets, *chore.NotificationMetadataV2.CircleGroupID)
		}

	}

	text := fmt.Sprintf("🎉 *%s* is completed! is off the list, %s! 🌟 ", chore.Name, user.DisplayName)
	for _, target := range targets {
		msg := tgbotapi.NewMessage(target, text)

		msg.ParseMode = "Markdown"
		_, err := bot.Send(msg)
		if err != nil {
			log.Error("Error sending message to user: ", tn.redact(err))
			log.Debug("Error sending message, chore: ", chore.Name, " user: ", user.DisplayName, " chatID: ", user.ChatID, " user id: ", user.ID)
		}
	}

}

func (tn *TelegramNotifier) SendNotification(c context.Context, notification *nModel.NotificationDetails) error {
	log := logging.FromContext(c)
	if notification.TargetID == "" {
		return errors.New("unable to send notification, targetID is empty")
	}
	chatID, err := strconv.ParseInt(notification.TargetID, 10, 64)
	if err != nil {
		log.Error("Error parsing chatID: ", err)
		return err
	}

	bot, err := tn.getBot()
	if err != nil {
		return err
	}

	msg := tgbotapi.NewMessage(chatID, notification.Text)
	msg.ParseMode = "Markdown"
	_, err = bot.Send(msg)
	if err != nil {
		err = tn.redact(err)
		log.Error("Error sending message to user: ", err)
		log.Debug("Error sending message, notification: ", notification.Text, " chatID: ", chatID)
		return err
	}
	return nil
}
