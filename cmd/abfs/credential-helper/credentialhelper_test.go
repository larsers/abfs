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

package credentialhelper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/oidclogin"
)

const runMainEnv = "ABFS_TEST_CREDENTIAL_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		os.Exit(Main())
	}
	os.Exit(m.Run())
}

func idToken(expiry time.Time) string {
	claims := fmt.Sprintf(`{"sub":"1","iat":%d,"exp":%d}`, expiry.Add(-time.Hour).Unix(), expiry.Unix())
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
}

func requireToken(t *testing.T, out []byte, token string, expiry time.Time) {
	t.Helper()
	var resp struct {
		Headers map[string][]string
		Expires time.Time
	}
	require.NoError(t, json.Unmarshal(out, &resp), "output: %s", out)
	require.Equal(t, map[string][]string{"authorization": {"Bearer " + token}}, resp.Headers)
	require.WithinDuration(t, expiry.Add(-expiryMargin), resp.Expires, 2*time.Second)
	require.Regexp(t, `"expires":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ"`, string(out))
}

func TestGet(t *testing.T) {
	const (
		bazelRequest = `{"uri":"https://abfs.example.com/google.bytestream.ByteStream"}`
		issuer       = "https://login.example.com"
	)
	loginFile := filepath.Join(t.TempDir(), "login.json")
	oidc := instance.AuthInfo{Type: instance.AuthTypeOIDC, OIDCIssuer: issuer, OIDCClientID: "abfs", LoginFile: loginFile}
	run := func(in string, authInfo instance.AuthInfo) ([]byte, error) {
		var out bytes.Buffer
		err := get(context.Background(), strings.NewReader(in), &out, authInfo)
		return out.Bytes(), err
	}

	out, err := run(bazelRequest, instance.AuthInfo{Type: instance.AuthTypeNone})
	require.NoError(t, err)
	// Buildbarn would keep an answer without an end for ever.
	require.Regexp(t, `^{"headers":{},"expires":"\d[^"]*Z"}\n$`, string(out))

	out, err = run(bazelRequest, oidc)
	require.ErrorContains(t, err, "You are not logged in")
	require.Empty(t, out)

	now := time.Now()
	token := idToken(now.Add(time.Hour))
	require.NoError(t, oidclogin.Save(context.Background(), loginFile, &oidclogin.Login{Issuer: issuer, ClientID: "abfs", IDToken: token, Received: now}))
	out, err = run(bazelRequest, oidc)
	require.NoError(t, err)
	requireToken(t, out, token, now.Add(time.Hour))

	for _, in := range []string{"", "get"} {
		_, err = run(in, oidc)
		require.ErrorContains(t, err, "failed to read the request")
	}
}

func TestCacheUntil(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct{ left, want time.Duration }{
		{time.Hour, 59 * time.Minute},
		{2 * time.Minute, time.Minute},
		{time.Minute, 30 * time.Second},
		{2 * time.Second, 5 * time.Second},
		{-time.Minute, 5 * time.Second},
	} {
		require.Equal(t, tt.want, cacheUntil(now.Add(tt.left), now).Sub(now), "%s left", tt.left)
	}
}

// helper returns a process that runs Main for an instance, which has no config file if config is empty.
func helper(ctx context.Context, t *testing.T, config string, args ...string) (cmd *exec.Cmd, dir string, stdout, stderr *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "work")
	require.NoError(t, os.Mkdir(dir, 0700))
	if config != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0600))
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd = exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "HOME="+base, "ABFS_BASE_DIR="+base, "ABFS_INSTANCE=work", "GOOGLE_APPLICATION_CREDENTIALS=")
	cmd.Stdin = strings.NewReader(`{"uri":"https://abfs.example.com"}`)
	stdout, stderr = new(bytes.Buffer), new(bytes.Buffer)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd, dir, stdout, stderr
}

func TestMain_Errors(t *testing.T) {
	for _, tt := range []struct {
		name, config string
		args         []string
		want         string
	}{
		{"no config", "", []string{"get"}, "has no config file"},
		{"broken config", "auth-type: [", []string{"get"}, "yaml: "},
		{"no audience", "auth-type: gcpsa", []string{"get"}, "needs an auth-audience"},
		{"no command", "auth-type: none", nil, `the only command is "get"`},
		{"other command", "auth-type: none", []string{"store"}, `the only command is "get"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd, _, stdout, stderr := helper(context.Background(), t, tt.config, tt.args...)
			require.Error(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Regexp(t, "(?m)^"+Name+": .*"+tt.want, stderr.String())
		})
	}
}

func TestMain_ServiceAccount(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	token := idToken(expiry)
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		if strings.HasSuffix(r.URL.Path, "/identity") && r.URL.Query().Get("audience") == "https://abfs.example.com" {
			_, _ = w.Write([]byte(token))
		}
	}))
	defer metadata.Close()
	cmd, _, stdout, stderr := helper(context.Background(), t, "auth-type: gcpsa\nauth-audience: https://abfs.example.com\n", "get")
	cmd.Env = append(cmd.Env, "GCE_METADATA_HOST="+strings.TrimPrefix(metadata.URL, "http://"))
	require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())
	requireToken(t, stdout.Bytes(), token, expiry)
}

// Bazel stops a slow helper with SIGTERM. A refresh still finishes, because its refresh token works only once.
func TestMain_SIGTERMDuringRefresh(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	newToken := idToken(expiry)
	asked, answer := make(chan struct{}), make(chan struct{})
	var issuer string
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			close(asked)
			<-answer
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "secret", "id_token": newToken, "refresh_token": "second"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
		})
	}))
	defer service.Close()
	issuer = service.URL

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, dir, stdout, stderr := helper(ctx, t, "auth-type: oidc\noidc-issuer: "+issuer+"\noidc-client-id: abfs\n", "get")
	loginFile := filepath.Join(dir, "login.json")
	received := time.Now().Add(-2 * time.Hour)
	require.NoError(t, oidclogin.Save(ctx, loginFile, &oidclogin.Login{
		Issuer: issuer, ClientID: "abfs", IDToken: idToken(received.Add(time.Hour)), RefreshToken: "first", Received: received,
	}))
	caFile := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw}), 0600))
	cmd.Env = append(cmd.Env, "SSL_CERT_FILE="+caFile)
	require.NoError(t, cmd.Start())
	select {
	case <-asked:
	case <-ctx.Done():
		_ = cmd.Wait()
		t.Fatalf("the helper did not refresh the login: %s", stderr.String())
	}
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	time.Sleep(100 * time.Millisecond)
	close(answer)
	require.NoError(t, cmd.Wait(), "stderr: %s", stderr.String())
	requireToken(t, stdout.Bytes(), newToken, expiry)
	login, err := oidclogin.Read(loginFile)
	require.NoError(t, err)
	require.Equal(t, "second", login.RefreshToken)
}
