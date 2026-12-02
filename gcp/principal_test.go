package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestEmailFromCredentialsJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"invalid json", "{", ""},
		{
			"service account key",
			`{"type":"service_account","client_email":"sa@p.iam.gserviceaccount.com"}`,
			"sa@p.iam.gserviceaccount.com",
		},
		{
			"impersonated",
			`{"type":"impersonated_service_account","service_account_impersonation_url":` +
				`"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/` +
				`kafka@p.iam.gserviceaccount.com:generateAccessToken"}`,
			"kafka@p.iam.gserviceaccount.com",
		},
		{"authorized user", `{"type":"authorized_user","client_id":"x"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, emailFromCredentialsJSON([]byte(tt.raw)))
		})
	}
}

func TestPrincipalResolver(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"email":"user@example.com"}`)
	}))
	defer srv.Close()
	vmAccount := func(context.Context) (string, error) { return "123-compute@developer.gserviceaccount.com", nil }

	tests := []struct {
		name     string
		resolver principalResolver
		want     string
	}{
		{"known email wins", principalResolver{known: "sa@p", metadataEmail: vmAccount}, "sa@p"},
		{"metadata credentials use the VM account", principalResolver{metadataEmail: vmAccount}, "123-compute@developer.gserviceaccount.com"},
		{"user credentials on a VM use tokeninfo", principalResolver{}, "user@example.com"},
		{
			"metadata failure falls back to tokeninfo",
			principalResolver{metadataEmail: func(context.Context) (string, error) { return "", errors.New("down") }},
			"user@example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.resolver.tokenInfoURL = srv.URL
			email, err := tt.resolver.resolve(context.Background(), &oauth2.Token{AccessToken: "t"})
			require.NoError(t, err)
			assert.Equal(t, tt.want, email)
		})
	}
}

func TestNewPrincipalResolver_MetadataOnlyWithoutCredentialsFile(t *testing.T) {
	user := newPrincipalResolver("", []byte(`{"type":"authorized_user","client_id":"x"}`))
	assert.Nil(t, user.metadataEmail, "user credentials on a VM must not take the VM's account")
	assert.Empty(t, user.known)

	assert.NotNil(t, newPrincipalResolver("", nil).metadataEmail, "credentials from the metadata server")
}

func TestTokenInfoEmail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Empty(t, r.URL.RawQuery, "the access token must not travel in the URL")
		_ = r.ParseForm()
		switch r.PostForm.Get("access_token") {
		case "good":
			fmt.Fprint(w, `{"email":"user@example.com"}`)
		case "noemail":
			fmt.Fprint(w, `{"scope":"cloud-platform"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	email, err := tokenInfoEmail(context.Background(), srv.Client(), srv.URL, "good")
	require.NoError(t, err)
	assert.Equal(t, "user@example.com", email)

	_, err = tokenInfoEmail(context.Background(), srv.Client(), srv.URL, "noemail")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "userinfo.email")

	_, err = tokenInfoEmail(context.Background(), srv.Client(), srv.URL, "bad")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 400")
}
