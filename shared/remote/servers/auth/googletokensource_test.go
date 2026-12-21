// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth/credentials"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/instance"
)

const testAudience = "https://abfs.example.com"

// setupHome gives the test a home directory without credentials, and returns the path of the login of gcloud.
func setupHome(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLOUDSDK_CONFIG", home)
	t.Setenv(credentialsEnv, "")
	t.Setenv("GCE_METADATA_HOST", "127.0.0.1:1")
	path := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	return path
}

func writeJSON(t *testing.T, path string, v any) {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0600))
}

// startServer returns the URL of a server that answers each request with reply.
func startServer(t *testing.T, code int, reply string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func requireTokenError(t *testing.T, err error, code codes.Code, final bool, msgs ...string) {
	t.Helper()
	var tokenErr *tokenError
	require.ErrorAs(t, err, &tokenErr)
	require.Equal(t, code, status.Code(err), "%v", err)
	require.Equal(t, final, tokenErr.final)
	for _, msg := range msgs {
		require.Contains(t, err.Error(), msg)
	}
	require.NotContains(t, err.Error(), "secret")
}

func TestFetchUserToken(t *testing.T) {
	const command = `Run "gcloud auth application-default login".`
	for _, tt := range []struct {
		name  string
		code  int
		reply string
		want  string
		err   codes.Code
		final bool
		msg   string
	}{
		{name: "token", code: 200, reply: `{"access_token":"secret","expires_in":60,"id_token":"a.b.c"}`, want: "a.b.c"},
		{name: "no ID token", code: 200, reply: `{"access_token":"secret","expires_in":60}`, err: codes.Unauthenticated, final: true, msg: "Your Google login has no ID token. " + command},
		{name: "ended", code: 400, reply: `{"error":"invalid_grant","error_description":"Bad Request"}`, err: codes.Unauthenticated, final: true, msg: "Your Google login has ended. " + command},
		{name: "refused", code: 401, reply: `{"error":"invalid_client","error_description":"Unauthorized"}`, err: codes.Unauthenticated, msg: "invalid_client Unauthorized"},
		{name: "server error", code: 503, reply: `secret`, err: codes.Unavailable, msg: "503 Service Unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := setupHome(t)
			writeJSON(t, path, map[string]string{
				"type": "authorized_user", "client_id": "id", "client_secret": "secret", "refresh_token": "secret",
				"token_uri": startServer(t, tt.code, tt.reply),
			})
			got, err := fetchUserToken(t.Context())
			require.Equal(t, tt.want, got)
			if tt.want != "" {
				require.NoError(t, err)
				return
			}
			requireTokenError(t, err, tt.err, tt.final, tt.msg)
		})
	}
}

func TestFetchUserToken_NoNetwork(t *testing.T) {
	path := setupHome(t)
	s := httptest.NewServer(nil)
	s.Close()
	writeJSON(t, path, map[string]string{"type": "authorized_user", "refresh_token": "secret", "token_uri": s.URL})
	_, err := fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unavailable, false, "failed to refresh the Google login")
}

func TestFetchUserToken_BadFile(t *testing.T) {
	path := setupHome(t)
	_, err := fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unauthenticated, true, "There is no Google login", `Run "gcloud auth application-default login".`)

	require.NoError(t, os.WriteFile(path, []byte(`{"refresh_token":"secret`), 0600))
	_, err = fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unauthenticated, false, path)

	writeJSON(t, path, map[string]string{"type": "service_account", "private_key": "secret"})
	_, err = fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unauthenticated, true, `"service_account"`, "auth-type to gcpsa")

	other := filepath.Join(t.TempDir(), "other.json")
	t.Setenv(credentialsEnv, other)
	_, err = fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unauthenticated, true, other+" needs the new login")
}

// A client can be created before the first login, and it notices the login without a restart.
func TestGenerateTokenSource_LoginLater(t *testing.T) {
	require := require.New(t)
	path := setupHome(t)
	ts, err := GenerateTokenSource(instance.AuthInfo{Type: instance.AuthTypeGCPUser})
	require.NoError(err)
	_, err = ts.Token(t.Context())
	require.Equal(codes.Unauthenticated, status.Code(err))

	want := idTokenFor(time.Now(), time.Hour)
	writeJSON(t, path, map[string]string{
		"type": "authorized_user", "refresh_token": "secret",
		"token_uri": startServer(t, 200, fmt.Sprintf(`{"access_token":"secret","id_token":%q}`, want)),
	})
	token, err := ts.Token(t.Context())
	require.NoError(err)
	require.Equal(want, token.AccessToken)
}

func TestGenerateTokenSource_Audience(t *testing.T) {
	setupHome(t)
	_, err := GenerateTokenSource(instance.AuthInfo{Type: instance.AuthTypeGCPSA})
	require.ErrorContains(t, err, "auth-audience")
	_, err = GenerateTokenSource(instance.AuthInfo{Type: instance.AuthTypeGCPSA, Audience: testAudience})
	require.NoError(t, err)
}

func TestServiceAccountFetcher_Metadata(t *testing.T) {
	want := idTokenFor(time.Now(), time.Hour)
	for _, tt := range []struct {
		name string
		code int
		err  string
	}{
		{name: "token", code: http.StatusOK},
		{name: "account not linked", code: http.StatusNotFound, err: "iam.gke.io/gcp-service-account"},
		{name: "refused", code: http.StatusForbidden, err: "403 no permission"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupHome(t)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/identity" || r.FormValue("audience") != testAudience || r.FormValue("format") != "full" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tt.code)
				if tt.code == http.StatusOK {
					_, _ = w.Write([]byte(want))
				} else {
					_, _ = w.Write([]byte("no permission\n"))
				}
			}))
			defer s.Close()
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(s.URL, "http://"))

			// The first answer is wrong, as on a machine that starts.
			ready := false
			f := &serviceAccountFetcher{audience: testAudience, onGoogleCloud: func(context.Context) bool { return ready }}
			_, err := f.fetch(t.Context())
			requireTokenError(t, err, codes.Unauthenticated, false, credentialsEnv)
			ready = true
			got, err := f.fetch(t.Context())
			if tt.err != "" {
				requireTokenError(t, err, codes.Unauthenticated, false, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestServiceAccountFetcher_MetadataTimeout(t *testing.T) {
	setupHome(t)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	f := &serviceAccountFetcher{audience: testAudience, onGoogleCloud: func(context.Context) bool { return true }}
	_, err := f.fetch(ctx)
	requireTokenError(t, err, codes.Unavailable, false, "metadata server")
}

func TestServiceAccountFetcher_Key(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	want := idTokenFor(time.Now(), time.Hour)
	for _, tt := range []struct {
		name  string
		code  int
		reply string
		err   codes.Code
	}{
		{name: "token", code: 200, reply: fmt.Sprintf(`{"id_token":%q}`, want)},
		{name: "deleted key", code: 400, reply: `{"error":"invalid_grant"}`, err: codes.Unauthenticated},
		{name: "server error", code: 503, reply: `{}`, err: codes.Unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The key wins over the metadata server, also on Google Cloud.
			path := setupHome(t)
			var audience string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if parts := strings.Split(r.FormValue("assertion"), "."); len(parts) == 3 {
					var claims struct {
						Audience string `json:"target_audience"`
					}
					b, _ := base64.RawURLEncoding.DecodeString(parts[1])
					_ = json.Unmarshal(b, &claims)
					audience = claims.Audience
				}
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.reply))
			}))
			defer s.Close()
			writeJSON(t, path, map[string]string{
				"type": "service_account", "client_email": "ci@example.iam.gserviceaccount.com", "token_uri": s.URL,
				"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
			})
			f := &serviceAccountFetcher{audience: testAudience, onGoogleCloud: func(context.Context) bool { return true }}
			got, err := f.fetch(t.Context())
			require.Equal(t, testAudience, audience)
			if tt.err != codes.OK {
				requireTokenError(t, err, tt.err, false)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestServiceAccountFetcher_BadFile(t *testing.T) {
	path := setupHome(t)
	f := &serviceAccountFetcher{audience: testAudience, onGoogleCloud: func(context.Context) bool { return true }}
	for _, tt := range []struct {
		file map[string]string
		msg  string
	}{
		{file: map[string]string{"type": "external_account"}, msg: "names no service account"},
		{file: map[string]string{"type": "authorized_user", "refresh_token": "secret"}, msg: "Set auth-type to gcpuser"},
		{file: map[string]string{"type": "gdch_service_account"}, msg: `"gdch_service_account"`},
	} {
		writeJSON(t, path, tt.file)
		_, err := f.fetch(t.Context())
		requireTokenError(t, err, codes.Unauthenticated, true, tt.msg, path)
	}

	t.Setenv(credentialsEnv, filepath.Join(t.TempDir(), "missing.json"))
	_, err := f.fetch(t.Context())
	requireTokenError(t, err, codes.Unauthenticated, false, credentialsEnv)
}

func TestServiceAccountError(t *testing.T) {
	impersonated := &credentialsFile{ImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/kim@example.iam.gserviceaccount.com:generateAccessToken"}
	impersonated.SourceCredentials.Type = credentials.AuthorizedUser
	for _, tt := range []struct {
		name  string
		file  *credentialsFile
		err   error
		code  codes.Code
		final bool
		msg   string
	}{
		{name: "IAM refuses", err: errors.New("impersonate: status code 403: no permission"), code: codes.Unauthenticated, msg: "no permission"},
		{name: "IAM is away", err: errors.New("impersonate: status code 503: away"), code: codes.Unavailable, msg: "away"},
		{name: "timeout", err: fmt.Errorf("impersonate: %w", context.DeadlineExceeded), code: codes.Unavailable},
		{name: "program output", err: errors.New("credentials: unable to parse \"response\": Hello\n{secret}"), code: codes.Unauthenticated, msg: `unable to parse "response"`},
		{name: "login of the source ended", file: impersonated, err: errors.New(`auth: "invalid_grant" "Bad Request"`), code: codes.Unauthenticated, final: true,
			msg: "--impersonate-service-account=kim@example.iam.gserviceaccount.com"},
		{name: "key refused", err: errors.New(`auth: "invalid_grant" "Invalid JWT"`), code: codes.Unauthenticated, msg: "Invalid JWT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := tt.file
			if file == nil {
				file = new(credentialsFile)
			}
			requireTokenError(t, serviceAccountError(file, tt.err), tt.code, tt.final, tt.msg)
		})
	}
}
