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

package instance

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthInfoValidate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		config  Config
		wantErr string
	}{
		{name: "other auth type", config: Config{AuthType: AuthTypeGCPUser}},
		{name: "good", config: Config{AuthType: AuthTypeOIDC, OIDCIssuer: "https://login.example.com", OIDCClientID: "abfs"}},
		{name: "no issuer", config: Config{AuthType: AuthTypeOIDC, OIDCClientID: "abfs"}, wantErr: "--oidc-issuer"},
		{name: "no client ID", config: Config{AuthType: AuthTypeOIDC, OIDCIssuer: "https://login.example.com"}, wantErr: "--oidc-client-id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, err := range []error{tt.config.Validate(), tt.config.GetAuthInfo().Validate()} {
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					continue
				}
				require.NoError(t, err)
			}
		})
	}
}

// The login page must come from this machine, whatever the central config says.
func TestCentralConfigCannotSetLoginService(t *testing.T) {
	require := require.New(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	falseIssuer, clientID, authType := "https://false.example.com", "false", AuthTypeOIDC
	remote := func(cacheDir string) *ConfigOptional {
		return &ConfigOptional{OIDCIssuer: &falseIssuer, OIDCClientID: &clientID, AuthType: &authType, CacheDir: &cacheDir}
	}
	requireFiltered := func(i *Instance, cacheDir string) {
		t.Helper()
		require.Equal(cacheDir, i.Config.CacheDir)
		require.Equal(AuthTypeOIDC, i.Config.AuthType)
		require.Empty(i.Config.OIDCIssuer)
		require.Empty(i.Config.OIDCClientID)
	}

	dir := t.TempDir()
	require.NoError(WriteConfig(filepath.Join(dir, ".remote-config"), remote("/local-copy"), true))
	i := NewInstance("test", dir, t.TempDir(), "abfs", &ConfigOptional{}, ABFSFlavor)
	requireFiltered(i, "/local-copy")

	i.SetNewRemoteConfig(remote("/from-server"))
	i.setConfig()
	requireFiltered(i, "/from-server")
	b, err := os.ReadFile(i.RemoteConfigFile)
	require.NoError(err)
	require.Contains(string(b), "/from-server")
	require.NotContains(string(b), "oidc-")

	i.NewRemoteConfig(remote("/new"))
	requireFiltered(i, "/new")
	require.Equal(1, bytes.Count(buf.Bytes(), []byte("\n")), buf.String())
	require.Contains(buf.String(), "ignoring oidc-issuer")

	issuer := "https://login.example.com"
	i.LocalConfig = &ConfigOptional{OIDCIssuer: &issuer}
	i.setConfig()
	require.Equal(issuer, i.Config.OIDCIssuer)
}

func TestLoginFileStaysLocal(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	c := DefaultConfig(dir)
	require.Equal(filepath.Join(dir, "login.json"), c.Clone().GetAuthInfo().LoginFile)
	b, err := json.Marshal(c)
	require.NoError(err)
	require.NotContains(string(b), "login.json")
}
