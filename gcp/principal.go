package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
)

const gcpTokenInfoURL = "https://oauth2.googleapis.com/tokeninfo" //nolint:gosec // public endpoint, not a credential

type principalResolver struct {
	known         string
	metadataEmail func(context.Context) (string, error) // nil unless ADC came from the metadata server
	tokenInfoURL  string
}

func newPrincipalResolver(configured string, credsJSON []byte) principalResolver {
	r := principalResolver{known: configured, tokenInfoURL: gcpTokenInfoURL}
	if r.known == "" {
		r.known = emailFromCredentialsJSON(credsJSON)
	}
	// ADC prefers credential files over the metadata server, so only an empty JSON means the token is the VM's.
	if len(credsJSON) == 0 {
		r.metadataEmail = func(ctx context.Context) (string, error) {
			return metadata.EmailWithContext(ctx, "default")
		}
	}
	return r
}

func (r principalResolver) resolve(ctx context.Context, tok *oauth2.Token) (string, error) {
	if r.known != "" {
		return r.known, nil
	}
	if r.metadataEmail != nil {
		if email, err := r.metadataEmail(ctx); err == nil && email != "" {
			return email, nil
		}
	}
	return tokenInfoEmail(ctx, &http.Client{Timeout: requestTimeout}, r.tokenInfoURL, tok.AccessToken)
}

func emailFromCredentialsJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var f struct {
		ClientEmail      string `json:"client_email"`
		ImpersonationURL string `json:"service_account_impersonation_url"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return ""
	}
	if f.ClientEmail != "" {
		return f.ClientEmail
	}
	// .../projects/-/serviceAccounts/<email>:generateAccessToken
	if i := strings.LastIndex(f.ImpersonationURL, "/serviceAccounts/"); i >= 0 {
		rest := f.ImpersonationURL[i+len("/serviceAccounts/"):]
		if j := strings.Index(rest, ":"); j >= 0 {
			return rest[:j]
		}
	}
	return ""
}

func tokenInfoEmail(ctx context.Context, client *http.Client, endpoint, accessToken string) (string, error) {
	form := url.Values{"access_token": {accessToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("tokeninfo request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tokeninfo returned HTTP %d", resp.StatusCode)
	}
	var info struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("failed to decode tokeninfo response: %w", err)
	}
	if info.Email == "" {
		return "", errors.New("tokeninfo response has no email; ADC must include the userinfo.email scope " +
			"or set the 'principal' option")
	}
	return info.Email, nil
}
