package verkada

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// A Verkada API token is valid for 30 minutes. We get a new one after 25 minutes,
	// so a token never expires in the middle of a scrape.
	tokenLifetime = 25 * time.Minute

	// Verkada returns no more than 200 items on each page.
	camerasPerPage = 200
	itemsPerPage   = 200

	// maxPages stops pagination loops if the API keeps returning a next page token.
	maxCameraPages = 500
	maxPages       = 500

	defaultRateLimitWait = 2 * time.Second
	maxRateLimitWait     = 10 * time.Second
)

type Client struct {
	httpClient *http.Client
	baseURL    string
	apiKey     string
	sleepFn    func(context.Context, time.Duration) error

	// Prometheus can scrape at the same time from two servers, so two goroutines can
	// use the client at once. The mutex protects the token fields.
	tokenMutex  sync.Mutex
	token       string
	tokenExpiry time.Time
}

type tokenResponse struct {
	Token string `json:"token"`
}

// NewClient returns a client for the Verkada API in one region, for example https://api.verkada.com.
func NewClient(baseURL string, apiKey string, timeout time.Duration) *Client {
	return &Client{
		httpClient: &http.Client{
			Timeout: timeout,

			// Do not follow redirects. Go keeps custom headers such as x-api-key when it
			// follows a redirect, so a redirect to another host could send it our API key.
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		sleepFn: sleepWithContext,
	}
}

// getToken returns a valid API token. It only calls POST /token when there is no token
// or the token is old. The API key goes only to /token. All other calls use the token.
func (client *Client) getToken(ctx context.Context) (string, error) {
	client.tokenMutex.Lock()
	defer client.tokenMutex.Unlock()

	if client.token != "" && time.Now().Before(client.tokenExpiry) {
		return client.token, nil
	}

	retriedRateLimit := false
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.baseURL+"/token", nil)
		if err != nil {
			return "", fmt.Errorf("create token request: %w", err)
		}

		request.Header.Set("accept", "application/json")
		request.Header.Set("x-api-key", client.apiKey)

		response, err := client.httpClient.Do(request)
		if err != nil {
			return "", fmt.Errorf("send token request: %w", err)
		}

		if response.StatusCode == http.StatusTooManyRequests && !retriedRateLimit {
			wait := parseRetryAfter(response.Header.Get("Retry-After"))
			drainAndClose(response.Body)
			retriedRateLimit = true

			if err := client.sleep(ctx, wait); err != nil {
				return "", fmt.Errorf("token request rate limited (HTTP 429): %w", err)
			}
			continue
		}

		if response.StatusCode != http.StatusOK {
			errBody := readErrorBody(response)
			drainAndClose(response.Body)
			return "", fmt.Errorf("token request returned HTTP status %s: %s", response.Status, errBody)
		}

		var tokenData tokenResponse
		err = json.NewDecoder(response.Body).Decode(&tokenData)
		drainAndClose(response.Body)
		if err != nil {
			return "", fmt.Errorf("decode token response: %w", err)
		}

		if tokenData.Token == "" {
			return "", fmt.Errorf("token response did not contain a token")
		}

		client.token = tokenData.Token
		client.tokenExpiry = time.Now().Add(tokenLifetime)

		return client.token, nil
	}
}

// forgetToken removes the saved token only if it still matches failedToken, so concurrent
// 401 responses cannot clear a fresh token that another goroutine just fetched.
func (client *Client) forgetToken(failedToken string) {
	client.tokenMutex.Lock()
	defer client.tokenMutex.Unlock()

	if client.token == failedToken {
		client.token = ""
	}
}

// getJSON sends a GET request with the API token and decodes the JSON response into result.
// It retries once on HTTP 401 (refreshes token) and once on HTTP 429 (honors Retry-After).
func (client *Client) getJSON(ctx context.Context, requestURL string, result any) error {
	retriedAuth := false
	retriedRateLimit := false

	for {
		token, err := client.getToken(ctx)
		if err != nil {
			return err
		}

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return fmt.Errorf("create request: %w", err)
		}

		request.Header.Set("accept", "application/json")
		request.Header.Set("x-verkada-auth", token)

		response, err := client.httpClient.Do(request)
		if err != nil {
			return fmt.Errorf("send request: %w", err)
		}

		if response.StatusCode == http.StatusUnauthorized && !retriedAuth {
			drainAndClose(response.Body)
			client.forgetToken(token)
			retriedAuth = true
			continue
		}

		if response.StatusCode == http.StatusTooManyRequests && !retriedRateLimit {
			wait := parseRetryAfter(response.Header.Get("Retry-After"))
			drainAndClose(response.Body)
			retriedRateLimit = true

			if err := client.sleep(ctx, wait); err != nil {
				return fmt.Errorf("verkada API rate limited (HTTP 429): %w", err)
			}
			continue
		}

		if response.StatusCode != http.StatusOK {
			errorBody := readErrorBody(response)
			drainAndClose(response.Body)

			return fmt.Errorf("verkada API returned HTTP status %s: %s", response.Status, errorBody)
		}

		err = json.NewDecoder(response.Body).Decode(result)
		drainAndClose(response.Body)

		if err != nil {
			return fmt.Errorf("decode response: %w", err)
		}

		return nil
	}
}

func (client *Client) sleep(ctx context.Context, d time.Duration) error {
	if client.sleepFn != nil {
		return client.sleepFn(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return defaultRateLimitWait
	}

	if secs, err := strconv.Atoi(header); err == nil && secs > 0 {
		wait := time.Duration(secs) * time.Second
		if wait > maxRateLimitWait {
			return maxRateLimitWait
		}
		return wait
	}

	if ts, err := http.ParseTime(header); err == nil {
		wait := time.Until(ts)
		if wait <= 0 {
			return defaultRateLimitWait
		}
		if wait > maxRateLimitWait {
			return maxRateLimitWait
		}
		return wait
	}

	return defaultRateLimitWait
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	_ = body.Close()
}

// readErrorBody returns the start of an error response. Verkada puts the reason for
// the error in the body (for example "Token expired"), so we add it to the error message.
func readErrorBody(response *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil {
		return "(could not read response body)"
	}

	return string(body)
}
