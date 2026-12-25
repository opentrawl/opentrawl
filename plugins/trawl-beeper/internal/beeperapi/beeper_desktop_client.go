package beeperapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/pluginproxy"
)

const (
	// DefaultBeeperAPIBaseURL is the loopback address served by Beeper Desktop's
	// local read-only HTTP API.
	DefaultBeeperAPIBaseURL = "http://127.0.0.1:23373"
	// DefaultBeeperRequestTimeout bounds each read-only HTTP GET request so an
	// App-Napped or unreachable Beeper Desktop process fails promptly without
	// hanging OpenTrawl.
	DefaultBeeperRequestTimeout = 15 * time.Second
	beeperChatsPageSize         = 50
)

// ErrBeeperRejectedToken reports that Beeper Desktop refused the Bearer token.
var ErrBeeperRejectedToken = errors.New("token rejected by Beeper Desktop")

// BeeperUnreachableError reports that no complete answer came from Beeper
// Desktop: the app is closed, asleep in macOS App Nap, or was not approved.
type BeeperUnreachableError struct {
	Cause error
}

func (e *BeeperUnreachableError) Error() string {
	return "no response from Beeper Desktop: " + e.Cause.Error()
}

func (e *BeeperUnreachableError) Unwrap() error {
	return e.Cause
}

// BeeperDesktopClient performs strictly read-only HTTP GET calls against
// Beeper Desktop's local HTTP API.
type BeeperDesktopClient struct {
	baseURL     string
	bearerToken string
	httpClient  *http.Client
}

// NewBeeperDesktopClient sends every request through the proxy of the HTTP
// client that OpenTrawl gives a plugin. Beeper Desktop speaks plain HTTP. For
// that Go asks a proxy to fetch the page, but OpenTrawl's proxy only opens
// tunnels, so the client dials a tunnel itself.
func NewBeeperDesktopClient(baseURL string, bearerToken string, pluginHTTPClient *http.Client, requestTimeout time.Duration) *BeeperDesktopClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return pluginproxy.DialTCPThroughHTTPClient(ctx, pluginHTTPClient, network, address)
	}
	return &BeeperDesktopClient{
		baseURL:     baseURL,
		bearerToken: bearerToken,
		httpClient:  &http.Client{Timeout: requestTimeout, Transport: transport},
	}
}

// ListAccounts fetches GET /v1/accounts.
func (client *BeeperDesktopClient) ListAccounts(ctx context.Context) ([]BeeperAccount, error) {
	var accounts []BeeperAccount
	if err := client.getJSON(ctx, "/v1/accounts", nil, &accounts); err != nil {
		return nil, fmt.Errorf("list Beeper accounts: %w", err)
	}
	return accounts, nil
}

// ListChatsPage fetches one page from GET /v1/chats. An empty cursor starts at
// the most recent chat.
func (client *BeeperDesktopClient) ListChatsPage(ctx context.Context, cursor string) (BeeperChatsPage, error) {
	query := olderThanCursor(cursor)
	query.Set("limit", strconv.Itoa(beeperChatsPageSize))
	var page BeeperChatsPage
	if err := client.getJSON(ctx, "/v1/chats", query, &page); err != nil {
		return BeeperChatsPage{}, fmt.Errorf("list Beeper chats: %w", err)
	}
	return page, nil
}

// ListChatMessagesPage fetches one page from GET /v1/chats/{chatID}/messages.
// An empty cursor starts at the newest message.
func (client *BeeperDesktopClient) ListChatMessagesPage(ctx context.Context, chatID string, cursor string) (BeeperMessagesPage, error) {
	var page BeeperMessagesPage
	if err := client.getJSON(ctx, "/v1/chats/"+url.PathEscape(chatID)+"/messages", olderThanCursor(cursor), &page); err != nil {
		return BeeperMessagesPage{}, fmt.Errorf("list Beeper messages: %w", err)
	}
	return page, nil
}

func olderThanCursor(cursor string) url.Values {
	query := url.Values{}
	if cursor != "" {
		query.Set("cursor", cursor)
		query.Set("direction", "before")
	}
	return query
}

// getJSON leaves the path out of its errors, because a chat ID can contain a
// phone number and errors reach the log.
func (client *BeeperDesktopClient) getJSON(ctx context.Context, path string, query url.Values, response any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+path, nil)
	if err != nil {
		return err
	}
	request.URL.RawQuery = query.Encode()
	request.Header.Set("Authorization", "Bearer "+client.bearerToken)
	request.Header.Set("Accept", "application/json")

	httpResponse, err := client.httpClient.Do(request)
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return &BeeperUnreachableError{Cause: err}
	}
	defer func() { _ = httpResponse.Body.Close() }()

	switch httpResponse.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d)", ErrBeeperRejectedToken, httpResponse.StatusCode)
	default:
		return fmt.Errorf("HTTP %d from Beeper Desktop", httpResponse.StatusCode)
	}
	body, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return &BeeperUnreachableError{Cause: err}
	}
	if err := json.Unmarshal(body, response); err != nil {
		return fmt.Errorf("decode Beeper Desktop response: %w", err)
	}
	return nil
}
