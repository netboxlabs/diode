package netboxdiodeplugin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	diodeErrors "github.com/netboxlabs/diode/diode-server/errors"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
)

func TestTransportSecurity(t *testing.T) {
	tests := []struct {
		name             string
		expectedInsecure bool
	}{
		{
			name:             "enable insecure mode",
			expectedInsecure: true,
		},
		{
			name:             "default secure TLS config",
			expectedInsecure: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanUpEnvVars()

			if tt.expectedInsecure {
				_ = os.Setenv(netboxdiodeplugin.TLSSkipVerifyEnvVarName, "true")
			}

			httpTransport := netboxdiodeplugin.NewHTTPTransport()
			assert.Equal(t, tt.expectedInsecure, httpTransport.TLSClientConfig.InsecureSkipVerify)
		})
	}
}

func TestNewClient(t *testing.T) {
	tests := []struct {
		name                      string
		baseURL                   string
		diodeAuthTokenURL         string
		diodeToNetBoxClientID     string
		diodeToNetBoxClientSecret string
		rateLimiterRPS            int
		rateLimiterBurst          int
		timeout                   string
		setTimeoutEnvVar          bool
		setTLSSkipEnvVar          bool
		shouldError               bool
	}{
		{
			name:                      "valid client",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               false,
		},
		{
			name:                      "invalid base URL",
			baseURL:                   "http://local\nhost",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "default timeout",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "",
			setTimeoutEnvVar:          false,
			setTLSSkipEnvVar:          false,
			shouldError:               false,
		},
		{
			name:                      "invalid timeout",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "-1",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "client ID not provided",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "client secret not provided",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "token URL not provided",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "set TLS skip verify",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          true,
			shouldError:               false,
		},
		{
			name:                      "invalid rate limiter rps parameter",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            0,
			rateLimiterBurst:          1,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
		{
			name:                      "invalid rate limiter burst parameter",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			rateLimiterRPS:            1,
			rateLimiterBurst:          0,
			timeout:                   "5",
			setTimeoutEnvVar:          true,
			setTLSSkipEnvVar:          false,
			shouldError:               true,
		},
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: false}))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanUpEnvVars()

			if tt.setTimeoutEnvVar {
				_ = os.Setenv(netboxdiodeplugin.TimeoutSecondsEnvVarName, tt.timeout)
			}
			if tt.setTLSSkipEnvVar {
				_ = os.Setenv(netboxdiodeplugin.TLSSkipVerifyEnvVarName, "true")
			}

			maxRetries := 3

			client, err := netboxdiodeplugin.NewClient(
				netboxdiodeplugin.ClientOptions{
					Logger:            logger,
					BaseURL:           tt.baseURL,
					ClientID:          tt.diodeToNetBoxClientID,
					ClientSecret:      tt.diodeToNetBoxClientSecret,
					TokenURL:          tt.diodeAuthTokenURL,
					RateLimitRPS:      tt.rateLimiterRPS,
					RateLimitBurstRPS: tt.rateLimiterBurst,
					MaxRetries:        maxRetries,
				})
			if tt.shouldError {
				require.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, client)
		})
	}
}

func TestGetDefaultBranch(t *testing.T) {
	tests := []struct {
		name                      string
		baseURL                   string
		diodeAuthTokenURL         string
		diodeToNetBoxClientID     string
		diodeToNetBoxClientSecret string
		mockServerResponse        string
		mockStatusCode            int
		rateLimiterRPS            int
		rateLimiterBurst          int
		maxRetries                int
		expectedBranch            *netboxdiodeplugin.Branch
		shouldError               bool
		expectedErrorString       string
	}{
		{
			name:                      "successful branch retrieval",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"branch": {"id": "abc123", "name": "dev-branch"}}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch: &netboxdiodeplugin.Branch{
				ID:   "abc123",
				Name: "dev-branch",
			},
			shouldError: false,
		},
		{
			name:                      "branch with status",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"branch": {"id": "abc123", "name": "dev-branch", "status": "merged"}}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch: &netboxdiodeplugin.Branch{
				ID:     "abc123",
				Name:   "dev-branch",
				Status: "merged",
			},
			shouldError: false,
		},
		{
			name:                      "missing default branch",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"branch": {"id": null, "name": null, "status": "missing"}}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch: &netboxdiodeplugin.Branch{
				Status: netboxdiodeplugin.BranchStatusMissing,
			},
			shouldError: false,
		},
		{
			name:                      "no default branch (null)",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"branch": null}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch:            nil,
			shouldError:               false,
		},
		{
			name:                      "HTTP 500 error",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"error": "Internal server error"}`,
			mockStatusCode:            http.StatusInternalServerError,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch:            nil,
			shouldError:               true,
			expectedErrorString:       "giving up after 4 attempt(s)",
		},
		{
			name:                      "HTTP 404 error returns sentinel error",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{"error": "Not found"}`,
			mockStatusCode:            http.StatusNotFound,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch:            nil,
			shouldError:               true,
			expectedErrorString:       "default branch not found",
		},
		{
			name:                      "invalid JSON response",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `{invalid json}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch:            nil,
			shouldError:               true,
			expectedErrorString:       "failed to unmarshal response body",
		},
		{
			name:                      "HTML error response",
			baseURL:                   "http://",
			diodeAuthTokenURL:         "http://diode-auth:8000/diode/auth/token",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			mockServerResponse:        `<html><body><h1>500 Internal Server Error</h1></body></html>`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch:            nil,
			shouldError:               true,
			expectedErrorString:       "failed to unmarshal response body",
		},
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: false}))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanUpEnvVars()

			expectedToken := "mocked-token"
			authTokenURL := "/diode/auth/token"
			mockOAuth2Server := newMockOAuth2Server(authTokenURL, requireCredentials(tt.diodeToNetBoxClientID, tt.diodeToNetBoxClientSecret), expectedToken)
			defer mockOAuth2Server.Close()

			mockOAuth2ServerURL := mockOAuth2Server.URL + authTokenURL

			handler := func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/diode/default-branch/", r.URL.Path)
				assert.Equal(t, fmt.Sprintf("Bearer %s", expectedToken), r.Header.Get("Authorization"))
				assert.Equal(t, fmt.Sprintf("%s/%s", netboxdiodeplugin.SDKName, netboxdiodeplugin.SDKVersion), r.Header.Get("User-Agent"))

				w.WriteHeader(tt.mockStatusCode)
				_, _ = w.Write([]byte(tt.mockServerResponse))
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/api/diode/default-branch/", handler)
			ts := httptest.NewServer(mux)
			defer ts.Close()

			baseURL := fmt.Sprintf("%s/api/diode", ts.URL)
			client, err := netboxdiodeplugin.NewClient(
				netboxdiodeplugin.ClientOptions{
					Logger:            logger,
					BaseURL:           baseURL,
					ClientID:          tt.diodeToNetBoxClientID,
					ClientSecret:      tt.diodeToNetBoxClientSecret,
					TokenURL:          mockOAuth2ServerURL,
					RateLimitRPS:      tt.rateLimiterRPS,
					RateLimitBurstRPS: tt.rateLimiterBurst,
					MaxRetries:        tt.maxRetries,
				})
			require.NoError(t, err)

			branch, err := client.GetDefaultBranch(context.Background())

			if tt.shouldError {
				require.Error(t, err)
				if tt.expectedErrorString != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorString)
				}
				// For 404 errors, verify it's the sentinel error
				if tt.mockStatusCode == http.StatusNotFound {
					assert.ErrorIs(t, err, netboxdiodeplugin.ErrDefaultBranchNotFound)
				}
				assert.Nil(t, branch)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedBranch, branch)
		})
	}
}

func TestGetDefaultBranchRateLimiting(t *testing.T) {
	tests := []struct {
		name                      string
		baseURL                   string
		diodeToNetBoxClientID     string
		diodeToNetBoxClientSecret string
		expectedCalls             int
		mockServerResponse        string
		mockStatusCode            int
		rateLimiterRPS            int
		rateLimiterBurst          int
		maxRetries                int
		expectedBranch            *netboxdiodeplugin.Branch
		shouldError               bool
	}{
		{
			name:                      "rate limited requests",
			diodeToNetBoxClientID:     "test",
			diodeToNetBoxClientSecret: "test",
			expectedCalls:             2,
			mockServerResponse:        `{"branch": {"id": "abc123", "name": "dev-branch"}}`,
			mockStatusCode:            http.StatusOK,
			rateLimiterRPS:            1,
			rateLimiterBurst:          1,
			maxRetries:                3,
			expectedBranch: &netboxdiodeplugin.Branch{
				ID:   "abc123",
				Name: "dev-branch",
			},
			shouldError: false,
		},
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: false}))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanUpEnvVars()
			actualCalls := 0

			expectedToken := "mocked-token"
			authTokenURL := "/diode/auth/token"
			mockOAuth2Server := newMockOAuth2Server(authTokenURL, requireCredentials(tt.diodeToNetBoxClientID, tt.diodeToNetBoxClientSecret), expectedToken)
			defer mockOAuth2Server.Close()

			mockOAuth2ServerURL := mockOAuth2Server.URL + authTokenURL

			handler := func(w http.ResponseWriter, r *http.Request) {
				actualCalls++
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/diode/default-branch/", r.URL.Path)
				assert.Equal(t, fmt.Sprintf("Bearer %s", expectedToken), r.Header.Get("Authorization"))
				assert.Equal(t, fmt.Sprintf("%s/%s", netboxdiodeplugin.SDKName, netboxdiodeplugin.SDKVersion), r.Header.Get("User-Agent"))

				w.WriteHeader(tt.mockStatusCode)
				_, _ = w.Write([]byte(tt.mockServerResponse))
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/api/diode/default-branch/", handler)
			ts := httptest.NewServer(mux)
			defer ts.Close()

			baseURL := fmt.Sprintf("%s/api/diode", ts.URL)

			client, err := netboxdiodeplugin.NewClient(
				netboxdiodeplugin.ClientOptions{
					Logger:            logger,
					BaseURL:           baseURL,
					ClientID:          tt.diodeToNetBoxClientID,
					ClientSecret:      tt.diodeToNetBoxClientSecret,
					TokenURL:          mockOAuth2ServerURL,
					RateLimitRPS:      tt.rateLimiterRPS,
					RateLimitBurstRPS: tt.rateLimiterBurst,
					MaxRetries:        tt.maxRetries,
				})
			require.NoError(t, err)

			// Make two calls to test rate limiting
			branch, err := client.GetDefaultBranch(context.Background())
			_, _ = client.GetDefaultBranch(context.Background())

			if tt.shouldError {
				require.Error(t, err)
				assert.Nil(t, branch)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedBranch, branch)
			assert.Equal(t, tt.mockStatusCode, http.StatusOK)
			assert.Equal(t, tt.expectedCalls, actualCalls)
		})
	}
}

func cleanUpEnvVars() {
	_ = os.Unsetenv(netboxdiodeplugin.TimeoutSecondsEnvVarName)
	_ = os.Unsetenv(netboxdiodeplugin.TLSSkipVerifyEnvVarName)
}

func requireCredentials(clientID, clientSecret string) map[string]string {
	return map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
	}
}

func newMockOAuth2Server(authTokenURL string, requiredParams map[string]string, mockedToken string) *httptest.Server {
	handler := http.NewServeMux()

	handler.HandleFunc(authTokenURL, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}

		for k, v := range requiredParams {
			if r.PostForm.Get(k) != v {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				if err := json.NewEncoder(w).Encode(map[string]string{
					"error":             "unauthorized",
					"error_description": "Authentication required",
				}); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				return
			}
		}

		// Simulate token response
		resp := map[string]any{
			"access_token": mockedToken,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        "dummy-scope",
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	})

	return httptest.NewServer(handler)
}

// netbox-branching rejects a request for a branch that is not ready with a
// plain-text body. The error must still marshal, so that the reconciler can
// store it on the ingestion log.
func TestBulkPlanErrorBodyIsStored(t *testing.T) {
	// The netbox-branching bodies are pinned here: a change to either text
	// silently drops the branch error code back to the generic one.
	tests := []struct {
		name          string
		statusCode    int
		body          string
		wantDetails   string
		branchRejects bool
	}{
		{name: "branch not ready", statusCode: http.StatusBadRequest, body: "Selected branch is not ready.", wantDetails: `"Selected branch is not ready."`, branchRejects: true},
		{name: "branch does not exist", statusCode: http.StatusBadRequest, body: "Invalid branch identifier", wantDetails: `"Invalid branch identifier"`, branchRejects: true},
		{name: "translated branch text", statusCode: http.StatusBadRequest, body: "La branche sélectionnée n'est pas prête.", wantDetails: `"La branche sélectionnée n'est pas prête."`},
		{name: "branch text on another status", statusCode: http.StatusForbidden, body: "Invalid branch identifier", wantDetails: `"Invalid branch identifier"`},
		{name: "json", statusCode: http.StatusBadRequest, body: `{"errors":["boom"]}`, wantDetails: `{"errors":["boom"]}`},
	}
	endpoints := []struct {
		name     string
		path     string
		wantCode diodeErrors.ErrorCode
		call     func(context.Context, *netboxdiodeplugin.Client) error
	}{
		{name: "bulk-plan", path: "/api/diode/bulk-plan/", wantCode: diodeErrors.ErrCodeOpsGenerateDiff, call: func(ctx context.Context, c *netboxdiodeplugin.Client) error {
			_, err := c.BulkPlan(ctx, netboxdiodeplugin.BulkPlanRequest{BranchID: "svwzcqhu"})
			return err
		}},
		{name: "bulk-plan-apply", path: "/api/diode/bulk-plan-apply/", wantCode: diodeErrors.ErrCodeOpsApplyChangeSet, call: func(ctx context.Context, c *netboxdiodeplugin.Client) error {
			_, err := c.BulkPlanApply(ctx, netboxdiodeplugin.BulkPlanApplyRequest{BranchID: "svwzcqhu"})
			return err
		}},
	}
	for _, ep := range endpoints {
		for _, tt := range tests {
			t.Run(ep.name+"/"+tt.name, func(t *testing.T) {
				cleanUpEnvVars()

				authTokenURL := "/diode/auth/token"
				oauth := newMockOAuth2Server(authTokenURL, requireCredentials("id", "secret"), "token")
				defer oauth.Close()

				mux := http.NewServeMux()
				mux.HandleFunc(ep.path, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.statusCode)
					_, _ = w.Write([]byte(tt.body))
				})
				ts := httptest.NewServer(mux)
				defer ts.Close()

				client, err := netboxdiodeplugin.NewClient(netboxdiodeplugin.ClientOptions{
					Logger:            slog.New(slog.DiscardHandler),
					BaseURL:           ts.URL + "/api/diode",
					ClientID:          "id",
					ClientSecret:      "secret",
					TokenURL:          oauth.URL + authTokenURL,
					RateLimitRPS:      1,
					RateLimitBurstRPS: 1,
				})
				require.NoError(t, err)

				callErr := ep.call(context.Background(), client)
				var csErr *changeset.Error
				require.ErrorAs(t, callErr, &csErr)
				require.JSONEq(t, tt.wantDetails, string(csErr.Details))
				wantCode := ep.wantCode
				if tt.branchRejects {
					wantCode = diodeErrors.ErrCodeBranchUnavailable
				}
				require.Equal(t, wantCode, csErr.Code)

				_, err = json.Marshal(callErr)
				require.NoError(t, err)
			})
		}
	}
}

// The auth service registers every client with the client_secret_post method, and
// Hydra rejects a client_secret_basic request with 401 invalid_client. The token
// request must therefore carry the credentials in the form body, not in an
// Authorization header.
func TestTokenRequestUsesClientSecretPost(t *testing.T) {
	cleanUpEnvVars()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: false}))

	const (
		clientID      = "diode-to-netbox"
		clientSecret  = "test-secret"
		expectedToken = "mocked-token"
	)

	var basicAttempts, formAttempts int
	mux := http.NewServeMux()
	mux.HandleFunc("/diode/auth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			basicAttempts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_client",
				"error_description": "The OAuth 2.0 Client supports client authentication method 'client_secret_post', but method 'client_secret_basic' was requested.",
			})
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("client_id") != clientID || r.PostForm.Get("client_secret") != clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		formAttempts++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": expectedToken,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	api := http.NewServeMux()
	api.HandleFunc("/api/diode/default-branch/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer %s", expectedToken) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"branch": {"id": "abc123", "name": "dev-branch"}}`))
	})
	tokenServer := httptest.NewServer(mux)
	defer tokenServer.Close()
	apiServer := httptest.NewServer(api)
	defer apiServer.Close()

	client, err := netboxdiodeplugin.NewClient(netboxdiodeplugin.ClientOptions{
		Logger:            logger,
		BaseURL:           apiServer.URL + "/api/diode",
		ClientID:          clientID,
		ClientSecret:      clientSecret,
		TokenURL:          tokenServer.URL + "/diode/auth/token",
		RateLimitRPS:      20,
		RateLimitBurstRPS: 1,
		MaxRetries:        1,
	})
	require.NoError(t, err)

	branch, err := client.GetDefaultBranch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &netboxdiodeplugin.Branch{ID: "abc123", Name: "dev-branch"}, branch)
	assert.Equal(t, 0, basicAttempts, "token request must not use client_secret_basic")
	assert.Equal(t, 1, formAttempts, "token request must send credentials in the form body")
}
