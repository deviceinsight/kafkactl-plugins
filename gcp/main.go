package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/deviceinsight/kafkactl/v5/pkg/plugins/auth"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var Version = "latest"
var BuildTime string
var GitCommit string

// userinfo.email lets the tokeninfo endpoint report the principal of user credentials.
var gcpScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
}

const gcpTokenHeader = `{"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}` //nolint:gosec // fixed JWT header, not a credential

// Must not exceed oauth2's ReuseTokenSource early expiry (10s), or a refresh gets the same cached token back.
const refreshBuffer = 10 * time.Second

// kafkactl calls Token() synchronously during the SASL handshake, so no network call may block indefinitely.
const requestTimeout = 10 * time.Second

type tokenProvider struct {
	logger    hclog.Logger
	mutex     sync.Mutex
	source    oauth2.TokenSource
	principal func(ctx context.Context, tok *oauth2.Token) (string, error)
	now       func() time.Time

	email        string
	replaceAt    time.Time
	currentToken string
}

func (t *tokenProvider) Init(options map[string]any, _ []string) error {

	t.logger.Debug("init", "options", options)

	var configured string
	if val, ok := options["principal"]; ok {
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("option 'principal' must be a string, got %T", val)
		}
		configured = s
	}

	httpCtx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: requestTimeout})
	creds, err := google.FindDefaultCredentials(httpCtx, gcpScopes...)
	if err != nil {
		return fmt.Errorf("failed to load Google Application Default Credentials "+
			"(run 'gcloud auth application-default login' or use Workload Identity): %w", err)
	}

	t.source = creds.TokenSource
	t.principal = newPrincipalResolver(configured, creds.JSON).resolve
	t.now = time.Now

	t.logger.Debug("plugin initialized")
	return nil
}

func (t *tokenProvider) Token() (string, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if t.currentToken != "" && t.now().Before(t.replaceAt) {
		t.logger.Debug("reusing cached token")
		return t.currentToken, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	if err := t.refresh(ctx); err != nil {
		return "", err
	}
	t.logger.Debug("fetched new token", "principal", t.email)
	return t.currentToken, nil
}

func (t *tokenProvider) refresh(ctx context.Context) error {
	tok, err := t.source.Token()
	if err != nil {
		return fmt.Errorf("failed to obtain Google access token: %w", err)
	}
	if t.email == "" {
		email, err := t.principal(ctx, tok)
		if err != nil {
			return fmt.Errorf("failed to resolve Google principal: %w", err)
		}
		t.email = email
	}
	now := t.now()
	expiry := tok.Expiry
	if expiry.IsZero() {
		expiry = now.Add(time.Hour)
	}
	t.currentToken = buildGCPToken(tok.AccessToken, t.email, expiry, now)
	t.replaceAt = expiry.Add(-refreshBuffer)
	return nil
}

func buildGCPToken(accessToken, email string, expiry, issuedAt time.Time) string {
	payload, _ := json.Marshal(struct {
		Exp int64  `json:"exp"`
		Iat int64  `json:"iat"`
		Iss string `json:"iss"`
		Sub string `json:"sub"`
	}{expiry.Unix(), issuedAt.Unix(), "Google", email})
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(gcpTokenHeader)) + "." +
		enc.EncodeToString(payload) + "." +
		enc.EncodeToString([]byte(accessToken))
}

func main() {

	logger := hclog.New(&hclog.LoggerOptions{
		Level:      hclog.Trace,
		Output:     os.Stderr,
		JSONFormat: true,
	})

	tokenProvider := &tokenProvider{
		logger: logger,
	}

	logger.Debug("gcp plugin started", "version", Version, "buildTime", BuildTime, "gitCommit", GitCommit)

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: auth.TokenProviderPluginSpec.Handshake,
		Plugins: map[string]plugin.Plugin{
			auth.TokenProviderPluginSpec.InterfaceIdentifier: &auth.TokenProviderPlugin{Impl: tokenProvider},
		},
	})
}
