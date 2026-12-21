package netboxdiodeplugin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
)

const invalidTokenBody = `{"detail":"Invalid token"}`

// tokenIssuer is an OAuth2 token endpoint that hands out token-1, token-2, ...
// and counts how often it was asked.
type tokenIssuer struct {
	fetches atomic.Int32
	*httptest.Server
}

func newTokenIssuer(t *testing.T) *tokenIssuer {
	ti := &tokenIssuer{}
	ti.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := ti.fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("token-%d", n),
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(ti.Close)
	return ti
}

// pluginCall is one request the plugin received.
type pluginCall struct {
	token string
	body  string
}

// fakePlugin answers /bulk-plan-apply/ with respond, recording each call.
type fakePlugin struct {
	mu    sync.Mutex
	calls []pluginCall
	*httptest.Server
}

func newFakePlugin(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, token string)) *fakePlugin {
	p := &fakePlugin{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		token := r.Header.Get("Authorization")[len("Bearer "):]
		p.mu.Lock()
		p.calls = append(p.calls, pluginCall{token: token, body: string(body)})
		p.mu.Unlock()
		respond(w, r, token)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *fakePlugin) tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, c := range p.calls {
		out = append(out, c.token)
	}
	return out
}

func refuse(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func accept(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"results":[]}`))
}

func newTestClient(t *testing.T, plugin *fakePlugin, issuer *tokenIssuer) *netboxdiodeplugin.Client {
	cleanUpEnvVars()
	client, err := netboxdiodeplugin.NewClient(netboxdiodeplugin.ClientOptions{
		Logger:            slog.New(slog.DiscardHandler),
		BaseURL:           plugin.URL,
		ClientID:          "id",
		ClientSecret:      "secret",
		TokenURL:          issuer.URL,
		RateLimitRPS:      1000,
		RateLimitBurstRPS: 1000,
	})
	require.NoError(t, err)
	return client
}

func bulkPlanApply(client *netboxdiodeplugin.Client) error {
	_, err := client.BulkPlanApply(context.Background(), netboxdiodeplugin.BulkPlanApplyRequest{
		Entities: []netboxdiodeplugin.BulkPlanEntity{{ID: "entity-1"}},
	})
	return err
}

func TestRefusedTokenIsReplacedAndRequestRetried(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "403 invalid token from the plugin", status: http.StatusForbidden, body: invalidTokenBody},
		{name: "401", status: http.StatusUnauthorized, body: `{"detail":"Authentication credentials were not provided."}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issuer := newTokenIssuer(t)
			plugin := newFakePlugin(t, func(w http.ResponseWriter, _ *http.Request, token string) {
				if token == "token-1" {
					refuse(w, tt.status, tt.body)
					return
				}
				accept(w)
			})
			client := newTestClient(t, plugin, issuer)

			require.NoError(t, bulkPlanApply(client))

			assert.Equal(t, []string{"token-1", "token-2"}, plugin.tokens())
			assert.Equal(t, int32(2), issuer.fetches.Load())
			assert.Equal(t, plugin.calls[0].body, plugin.calls[1].body, "the retry resends the same body")
			assert.Contains(t, plugin.calls[1].body, "entity-1")

			// The new token is cached: the next request fetches no token.
			require.NoError(t, bulkPlanApply(client))
			assert.Equal(t, []string{"token-1", "token-2", "token-2"}, plugin.tokens())
			assert.Equal(t, int32(2), issuer.fetches.Load())
		})
	}
}

func TestOtherForbiddenIsNotRetried(t *testing.T) {
	issuer := newTokenIssuer(t)
	plugin := newFakePlugin(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		refuse(w, http.StatusForbidden, `{"detail":"You do not have permission to perform this action."}`)
	})
	client := newTestClient(t, plugin, issuer)

	require.Error(t, bulkPlanApply(client))

	assert.Equal(t, []string{"token-1"}, plugin.tokens())
	assert.Equal(t, int32(1), issuer.fetches.Load())
}

func TestRefusedTokenIsRetriedOnlyOnce(t *testing.T) {
	issuer := newTokenIssuer(t)
	plugin := newFakePlugin(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		refuse(w, http.StatusForbidden, invalidTokenBody)
	})
	client := newTestClient(t, plugin, issuer)

	err := bulkPlanApply(client)

	require.ErrorContains(t, err, "Invalid token")
	assert.Equal(t, []string{"token-1", "token-2"}, plugin.tokens())
	assert.Equal(t, int32(2), issuer.fetches.Load())
}

// Many workers refused for the same token fetch exactly one new token.
func TestConcurrentRefusalsFetchOneNewToken(t *testing.T) {
	const workers = 20
	issuer := newTokenIssuer(t)

	// Hold every token-1 request until all workers have sent one, so that all
	// of them are refused for the same token.
	var arrived sync.WaitGroup
	arrived.Add(workers)
	plugin := newFakePlugin(t, func(w http.ResponseWriter, r *http.Request, token string) {
		if token == "token-1" && r.URL.Path == "/bulk-plan-apply/" {
			arrived.Done()
			arrived.Wait()
			refuse(w, http.StatusForbidden, invalidTokenBody)
			return
		}
		accept(w)
	})
	client := newTestClient(t, plugin, issuer)
	// Cache token-1 first, so that every worker sends it.
	_, _ = client.GetDefaultBranch(context.Background())

	errs := make(chan error, workers)
	for range workers {
		go func() { errs <- bulkPlanApply(client) }()
	}
	for range workers {
		require.NoError(t, <-errs)
	}

	assert.Equal(t, int32(2), issuer.fetches.Load())
	counts := map[string]int{}
	for _, tok := range plugin.tokens() {
		counts[tok]++
	}
	assert.Equal(t, map[string]int{"token-1": workers + 1, "token-2": workers}, counts)
}
