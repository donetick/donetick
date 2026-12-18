package telegram

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	nModel "donetick.com/core/internal/notifier/model"
	"github.com/stretchr/testify/require"
)

const testToken = "123456:secret-token"

func TestReconnectsAfterFailedStartup(t *testing.T) {
	var failing atomic.Bool
	failing.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`, http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"test_bot"}}`)
	}))
	defer api.Close()

	tn := &TelegramNotifier{token: testToken, apiEndpoint: api.URL + "/bot%s/%s"}
	_, err := tn.getBot()
	require.Error(t, err)

	failing.Store(false)
	bot, err := tn.getBot()
	require.NoError(t, err)
	require.NotNil(t, bot)
}

func TestErrorsDoNotLeakToken(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	api.Close() // a refused connection returns a *url.Error that includes the URL

	tn := &TelegramNotifier{token: testToken, apiEndpoint: api.URL + "/bot%s/%s"}
	err := tn.SendNotification(context.Background(), &nModel.NotificationDetails{
		Notification: nModel.Notification{TargetID: "1", Text: "hi"},
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), testToken)
	require.Contains(t, err.Error(), "<redacted>")
}
