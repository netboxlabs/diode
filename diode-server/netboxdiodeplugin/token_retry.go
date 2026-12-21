package netboxdiodeplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// tokenSource caches one access token and fetches a new one when it expires
// (with x/oauth2's usual 10 s margin) or after Invalidate drops it.
// x/oauth2's ReuseTokenSource has no way to drop a cached token.
type tokenSource struct {
	config *clientcredentials.Config
	logger *slog.Logger

	mu    sync.Mutex
	token *oauth2.Token
}

// Token returns the cached token, or fetches a new one. The fetch runs under
// the lock, so concurrent callers wait for one fetch instead of each doing one.
func (s *tokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token.Valid() {
		return s.token, nil
	}
	// Config.Token always fetches: it wraps a fresh source on each call.
	token, err := s.config.Token(context.Background())
	if err != nil {
		return nil, err
	}
	s.logger.Info("fetched a new NetBox access token", "expiry", token.Expiry)
	s.token = token
	return token, nil
}

// Invalidate drops the cached token if it is still the refused one. When many
// requests are refused for the same token, the first call drops it and the
// rest leave the new token in place, so only one new token is fetched.
func (s *tokenSource) Invalidate(refused string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != nil && s.token.AccessToken == refused {
		s.token = nil
	}
}

// tokenRetryTransport retries a request once with a new token when NetBox
// refuses its token. A request can wait in a queue in front of NetBox until
// its token has expired; without this retry the refusal is final.
type tokenRetryTransport struct {
	base   http.RoundTripper // the oauth2.Transport that reads source
	source *tokenSource
	logger *slog.Logger
}

func (t *tokenRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	refused := refusedToken(resp)
	if refused == "" {
		return resp, nil
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		if retry.Body, err = req.GetBody(); err != nil {
			return resp, nil
		}
	} else if req.Body != nil && req.Body != http.NoBody {
		return resp, nil // the body cannot be sent again
	}
	_ = resp.Body.Close()
	t.logger.Warn("NetBox refused the access token, retrying once with a new token",
		"status", resp.StatusCode, "path", req.URL.Path)
	t.source.Invalidate(refused)
	return t.base.RoundTrip(retry)
}

// refusedToken returns the access token NetBox refused, or "" when resp is
// not a token refusal. The diode plugin answers 403 {"detail":"Invalid token"}
// for a token it does not accept; 401 is the standard answer. Other 403s are
// permission errors that a new token does not fix. resp.Body stays readable.
func refusedToken(resp *http.Response) string {
	switch resp.StatusCode {
	case http.StatusUnauthorized:
	case http.StatusForbidden:
		// A read error leaves a partial body; the 403 fails the call either way.
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var detail struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &detail) != nil || detail.Detail != "Invalid token" {
			return ""
		}
	default:
		return ""
	}
	if resp.Request == nil {
		return ""
	}
	// http.Transport sets resp.Request to the request it sent, with the
	// Authorization header that oauth2.Transport added.
	return strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer ")
}
