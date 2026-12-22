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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
			f := &serviceAccountFetcher{audience: testAudience, timeout: refreshTimeout, onGoogleCloud: func(context.Context) bool { return ready }}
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
	f := &serviceAccountFetcher{audience: testAudience, timeout: refreshTimeout, onGoogleCloud: func(context.Context) bool { return true }}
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
			f := &serviceAccountFetcher{audience: testAudience, timeout: refreshTimeout, onGoogleCloud: func(context.Context) bool { return true }}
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
	f := &serviceAccountFetcher{audience: testAudience, timeout: refreshTimeout, onGoogleCloud: func(context.Context) bool { return true }}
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
	workforce := &credentialsFile{ImpersonationURL: impersonated.ImpersonationURL}
	workforce.SourceCredentials.Type = credentials.ExternalAccountAuthorizedUser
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
			msg: "login --impersonate-service-account=kim@example.iam.gserviceaccount.com"},
		{name: "workforce login of the source ended", file: workforce, err: errors.New(`auth: "invalid_grant" "Bad Request"`), code: codes.Unauthenticated, final: true,
			msg: "login --login-config=<login configuration file> --impersonate-service-account=kim@example.iam.gserviceaccount.com"},
		{name: "connection lost", err: fmt.Errorf("auth: cannot fetch token: %w", postError("http2: client connection lost")), code: codes.Unavailable},
		{name: "program failed", err: fmt.Errorf("impersonate: unable to generate ID token: %w", postError("credentials: executable command failed with exit code 1")), code: codes.Unauthenticated, msg: "exit code 1"},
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

func postError(msg string) error {
	return &url.Error{Op: "Post", URL: "https://example.com", Err: errors.New(msg)}
}

// setTransport replaces the transport that the Google libraries start from.
func setTransport(t *testing.T, transport *http.Transport) {
	old := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = old })
}

func dialServer(s *httptest.Server) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, s.Listener.Addr().String())
	}
}

// startGoogle sends all requests of the Google libraries to a local server, whatever their host is.
func startGoogle(t *testing.T, h http.HandlerFunc) {
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	transport := s.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = dialServer(s)
	setTransport(t, transport)
}

const impersonationURL = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/ci@example.iam.gserviceaccount.com:generateAccessToken"

func userFile() map[string]any {
	return map[string]any{
		"type": "authorized_user", "client_id": "id", "client_secret": "secret", "refresh_token": "secret",
		"token_uri": "https://oauth2.googleapis.com/token",
	}
}

func impersonatedFile(source map[string]any) map[string]any {
	return map[string]any{"type": "impersonated_service_account", "service_account_impersonation_url": impersonationURL, "source_credentials": source}
}

func federationFile(source map[string]any) map[string]any {
	return map[string]any{
		"type":                              "external_account",
		"audience":                          "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/ci/providers/ci",
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"service_account_impersonation_url": impersonationURL,
		"credential_source":                 source,
	}
}

func fileSource(t *testing.T) map[string]any {
	path := filepath.Join(t.TempDir(), "subject")
	require.NoError(t, os.WriteFile(path, []byte("subject-token"), 0600))
	return map[string]any{"file": path}
}

func programSource(t *testing.T, script string) map[string]any {
	t.Setenv("GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES", "1")
	path := filepath.Join(t.TempDir(), "login.sh")
	require.NoError(t, os.WriteFile(path, []byte(script), 0600))
	return map[string]any{"executable": map[string]any{"command": "sh " + path}}
}

func TestServiceAccountFetcher_ImpersonationAndFederation(t *testing.T) {
	const slowProgram = `sleep 0.2
echo '{"version":1,"success":true,"token_type":"urn:ietf:params:oauth:token-type:jwt","id_token":"subject-token"}'
`
	const sourceReply = `{"access_token":"source-token","token_type":"Bearer","expires_in":3600}`
	want := idTokenFor(time.Now(), time.Hour)
	for _, tt := range []struct {
		name string
		file func(t *testing.T) map[string]any
		// timeout is shorter than a slow program.
		timeout time.Duration
		// failPath is the request that gets the answer failCode and failReply.
		failPath  string
		failCode  int
		failReply string
		err       codes.Code
		final     bool
		msg       string
	}{
		{name: "impersonation", file: func(*testing.T) map[string]any { return impersonatedFile(userFile()) }},
		{name: "federation", file: func(t *testing.T) map[string]any { return federationFile(fileSource(t)) }},
		{name: "slow program", timeout: 50 * time.Millisecond,
			file: func(t *testing.T) map[string]any { return federationFile(programSource(t, slowProgram)) }},
		{name: "impersonation with a slow program", timeout: 50 * time.Millisecond,
			file: func(t *testing.T) map[string]any {
				source := federationFile(programSource(t, slowProgram))
				delete(source, "service_account_impersonation_url")
				return impersonatedFile(source)
			}},
		{name: "program failed", err: codes.Unauthenticated, msg: "exit code 3",
			file: func(t *testing.T) map[string]any { return federationFile(programSource(t, "exit 3")) }},
		{name: "login of the source ended", failPath: "/token", failCode: 400, failReply: `{"error":"invalid_grant"}`, err: codes.Unauthenticated, final: true,
			msg:  "--impersonate-service-account=ci@example.iam.gserviceaccount.com",
			file: func(*testing.T) map[string]any { return impersonatedFile(userFile()) }},
		{name: "federation refused", failPath: "/v1/token", failCode: 400, failReply: `{"error":"invalid_grant"}`, err: codes.Unauthenticated, msg: "invalid_grant",
			file: func(t *testing.T) map[string]any { return federationFile(fileSource(t)) }},
		{name: "federation is away", failPath: "/v1/token", failCode: 503, err: codes.Unavailable, msg: "503",
			file: func(t *testing.T) map[string]any { return federationFile(fileSource(t)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := setupHome(t)
			writeJSON(t, path, tt.file(t))
			startGoogle(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == tt.failPath:
					w.WriteHeader(tt.failCode)
					_, _ = w.Write([]byte(tt.failReply))
				case r.URL.Path == "/token" && r.FormValue("grant_type") == "refresh_token",
					r.URL.Path == "/v1/token" && r.FormValue("subject_token") == "subject-token":
					_, _ = w.Write([]byte(sourceReply))
				case r.URL.Path == "/v1/projects/-/serviceAccounts/ci@example.iam.gserviceaccount.com:generateIdToken" && r.Header.Get("Authorization") == "Bearer source-token":
					var req struct {
						Audience string `json:"audience"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					if req.Audience != testAudience {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = fmt.Fprintf(w, `{"token":%q}`, want)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			timeout := refreshTimeout
			if tt.timeout != 0 {
				timeout = tt.timeout
			}
			f := &serviceAccountFetcher{audience: testAudience, timeout: timeout}
			got, err := f.fetch(t.Context())
			if tt.err != codes.OK {
				requireTokenError(t, err, tt.err, tt.final, tt.msg)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

// Without a credentials program, the short limit holds.
func TestServiceAccountFetcher_Timeout(t *testing.T) {
	writeJSON(t, setupHome(t), federationFile(fileSource(t)))
	startGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	f := &serviceAccountFetcher{audience: testAudience, timeout: 50 * time.Millisecond}
	_, err := f.fetch(t.Context())
	requireTokenError(t, err, codes.Unavailable, false, "deadline exceeded")
}

func TestCredentialSource_Timeout(t *testing.T) {
	for _, tt := range []struct {
		source string
		want   time.Duration
	}{
		{source: `{"file":"/token"}`},
		{source: `{"executable":{"command":"login"}}`, want: 30 * time.Second},
		{source: `{"executable":{"command":"login","timeout_millis":120000}}`, want: 2 * time.Minute},
	} {
		file, err := parseCredentials("file", fmt.Appendf(nil, `{"credential_source":%s,"source_credentials":{"credential_source":%[1]s}}`, tt.source))
		require.NoError(t, err)
		require.Equal(t, tt.want, file.CredentialSource.timeout())
		require.Equal(t, tt.want, file.SourceCredentials.CredentialSource.timeout())
	}
}

// A laptop in a hotel or behind a company proxy has a good login, but nobody can check it.
func TestFetch_NoAnswer(t *testing.T) {
	proxy := func(code int) func(t *testing.T) *http.Transport {
		return func(t *testing.T) *http.Transport {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
			t.Cleanup(s.Close)
			proxyURL, err := url.Parse(s.URL)
			require.NoError(t, err)
			return &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		}
	}
	for _, tt := range []struct {
		name      string
		transport func(t *testing.T) *http.Transport
	}{
		{name: "proxy 407", transport: proxy(http.StatusProxyAuthRequired)},
		{name: "proxy 502", transport: proxy(http.StatusBadGateway)},
		{name: "proxy 503", transport: proxy(http.StatusServiceUnavailable)},
		{name: "wrong certificate", transport: func(t *testing.T) *http.Transport {
			s := httptest.NewTLSServer(nil)
			t.Cleanup(s.Close)
			return &http.Transport{DialContext: dialServer(s)}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := setupHome(t)
			setTransport(t, tt.transport(t))
			writeJSON(t, path, userFile())
			_, err := fetchUserToken(t.Context())
			requireTokenError(t, err, codes.Unavailable, false, "failed to refresh the Google login")

			f := &serviceAccountFetcher{audience: testAudience, timeout: refreshTimeout}
			for _, file := range []map[string]any{impersonatedFile(userFile()), federationFile(fileSource(t))} {
				writeJSON(t, path, file)
				_, err = f.fetch(t.Context())
				requireTokenError(t, err, codes.Unavailable, false, "failed to get a token for the service account")
			}
		})
	}
}

// The library gives an answer that breaks off without its cause.
func TestFetchUserToken_AnswerBreaksOff(t *testing.T) {
	path := setupHome(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{"))
	}))
	defer s.Close()
	writeJSON(t, path, map[string]string{"type": "authorized_user", "refresh_token": "secret", "token_uri": s.URL})
	_, err := fetchUserToken(t.Context())
	requireTokenError(t, err, codes.Unavailable, false)
}
