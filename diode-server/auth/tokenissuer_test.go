package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// stubIssuer is a TokenIssuer that rejects any secret other than testClientSecret.
type stubIssuer struct {
	err   error
	calls int
}

func (i *stubIssuer) IssueToken(_ context.Context, _ http.Header, body []byte) (*TokenResponse, error) {
	i.calls++
	if i.err != nil {
		return nil, i.err
	}

	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}

	header := http.Header{"Content-Type": {"application/json"}}
	if form.Get("client_secret") != testClientSecret {
		return &TokenResponse{
			StatusCode: http.StatusUnauthorized,
			Header:     header,
			Body:       []byte(`{"error":"invalid_client"}`),
		}, nil
	}
	return &TokenResponse{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       []byte(`{"access_token":"issued","token_type":"bearer","expires_in":3600}`),
	}, nil
}

func newIssuerServer(t *testing.T, issuer TokenIssuer, cfg TokenCacheConfig) (*Server, *upstream) {
	t.Helper()

	up := newUpstream(t)
	s := newTestServer(t, up.server.URL, cfg)
	WithTokenIssuer(issuer)(s)
	return s, up
}

func TestTokenIssuerReplacesUpstream(t *testing.T) {
	for name, cfg := range map[string]TokenCacheConfig{
		"without cache": {},
		"with cache":    testCacheConfig(),
	} {
		t.Run(name, func(t *testing.T) {
			s, up := newIssuerServer(t, &stubIssuer{}, cfg)

			rec := tokenRequest(t, s, clientCredentialsForm(testClientSecret, "diode:ingest"))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "issued", decodeToken(t, rec)["access_token"])

			rec = tokenRequest(t, s, clientCredentialsForm("wrong-secret", "diode:ingest"))
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.JSONEq(t, `{"error":"invalid_client"}`, rec.Body.String())

			require.Zero(t, up.calls.Load())
		})
	}
}

func TestTokenIssuerResponsesAreCached(t *testing.T) {
	issuer := &stubIssuer{}
	s, _ := newIssuerServer(t, issuer, testCacheConfig())

	for range 3 {
		rec := tokenRequest(t, s, clientCredentialsForm(testClientSecret, "diode:ingest"))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	require.Equal(t, 1, issuer.calls)
}

func TestTokenIssuerErrorIsBadGateway(t *testing.T) {
	s, up := newIssuerServer(t, &stubIssuer{err: errors.New("no signing key")}, TokenCacheConfig{})

	rec := tokenRequest(t, s, clientCredentialsForm(testClientSecret, "diode:ingest"))
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.NotContains(t, rec.Body.String(), "no signing key")
	require.Zero(t, up.calls.Load())
}

// emptyIssuer breaks the TokenIssuer contract: it returns neither a response nor an error.
type emptyIssuer struct{}

func (emptyIssuer) IssueToken(context.Context, http.Header, []byte) (*TokenResponse, error) {
	return nil, nil
}

func TestTokenIssuerWithoutResponseIsBadGateway(t *testing.T) {
	for name, cfg := range map[string]TokenCacheConfig{
		"without cache": {},
		"with cache":    testCacheConfig(),
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newIssuerServer(t, emptyIssuer{}, cfg)

			rec := tokenRequest(t, s, clientCredentialsForm(testClientSecret, "diode:ingest"))
			require.Equal(t, http.StatusBadGateway, rec.Code)
		})
	}
}

func TestWithKeyfuncDoesNotFetchUpstreamKeys(t *testing.T) {
	fetched := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()
	t.Setenv("OAUTH2_PUBLIC_SERVER_URL", upstream.URL)

	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyfunc := func(*jwt.Token) (any, error) { return public, nil }

	s, err := NewServer(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), JWTParser{}, nil, &DefaultTokenOwner{}, WithKeyfunc(keyfunc))
	require.NoError(t, err)

	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"sub": testClientID,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(private)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/introspect", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.GetMux().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp IntrospectResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, testClientID, resp.Subject)
	require.False(t, fetched)
}
