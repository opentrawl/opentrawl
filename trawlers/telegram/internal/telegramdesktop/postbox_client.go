package telegramdesktop

import (
	"context"
	"net/http"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/td/telegram"
	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/telegramdesktop/postbox"
	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/telegramnetwork"
)

// newPostboxClient connects with the session of Telegram for macOS. gotd tries
// a lost or refused connection again for ever unless the backoff has an end,
// and an update without a network would then never finish.
func newPostboxClient(ctx context.Context, native *postbox.NativeSession, httpClient *http.Client, middlewares ...telegram.Middleware) (*telegram.Client, error) {
	storage, err := postboxSessionStorage(ctx, native)
	if err != nil {
		return nil, err
	}
	return telegram.NewClient(telegramMacAPIID, telegramMacAPIHash, telegram.Options{
		DC:             native.DCID,
		SessionStorage: storage,
		NoUpdates:      true,
		AllowCDN:       true,
		DialTimeout:    15 * time.Second,
		Resolver:       telegramnetwork.Resolver(httpClient),
		ReconnectionBackoff: func() backoff.BackOff {
			return backoff.NewExponentialBackOff(
				backoff.WithInitialInterval(250*time.Millisecond),
				backoff.WithMaxInterval(3*time.Second),
				backoff.WithMaxElapsedTime(30*time.Second),
			)
		},
		Middlewares: middlewares,
		Device: telegram.DeviceConfig{
			DeviceModel:    "Mac",
			SystemVersion:  "macOS",
			AppVersion:     "11.15",
			SystemLangCode: "en-US",
			LangPack:       "macos",
			LangCode:       "en",
		},
	}), nil
}
