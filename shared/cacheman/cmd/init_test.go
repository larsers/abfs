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

package cacheman

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/systemd"
)

func TestInit_MissingLoginService(t *testing.T) {
	authType, issuer, clientID, overwrite := instance.AuthTypeOIDC, "https://login.example.com", "abfs", true
	for _, tt := range []struct {
		name    string
		config  string
		flags   instance.ConfigOptional
		wantErr string
	}{
		{name: "no issuer", flags: instance.ConfigOptional{AuthType: &authType, OIDCClientID: &clientID}, wantErr: "--oidc-issuer"},
		{name: "no client ID", flags: instance.ConfigOptional{AuthType: &authType, OIDCIssuer: &issuer}, wantErr: "--oidc-client-id"},
		{name: "overwrites the issuer", config: "oidc-issuer: https://login.example.com\noidc-client-id: abfs\n",
			flags: instance.ConfigOptional{AuthType: &authType, WriteToConfig: &overwrite}, wantErr: "--oidc-issuer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			dir := t.TempDir()
			configFile := filepath.Join(dir, "config")
			if tt.config != "" {
				require.NoError(os.WriteFile(configFile, []byte(tt.config), 0600))
			}
			inst := instance.NewInstance("test", dir, t.TempDir(), "abfs", &tt.flags, instance.ABFSFlavor)
			c := NewInitCmd(&cachemanCmd{ConfigProvider: &cmd.ConfigProvider{Instance: inst, Config: inst.Config}})
			require.ErrorContains(c.init(t.Context()), tt.wantErr)
			b, _ := os.ReadFile(configFile)
			require.Equal(tt.config, string(b))
		})
	}
}

func TestCheckUnitBaseDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	svc := systemd.Service{Name: "cacheman@test"}

	// No unit file yet.
	require.NoError(t, checkUnitBaseDir(svc, "/home/me/.abfs"))

	require.NoError(t, os.MkdirAll(filepath.Dir(svc.UnitFile()), 0700))
	writeUnit := func(execStart string) {
		unit := "[Unit]\nDescription=x\n\n[Service]\nExecStart=" + execStart + "\n"
		require.NoError(t, os.WriteFile(svc.UnitFile(), []byte(unit), 0600))
	}

	writeUnit("/bin/abfs --instance test --abfs-base-dir /home/me/.abfs cacheman run --logfile /l")
	require.NoError(t, checkUnitBaseDir(svc, "/home/me/.abfs"))
	err := checkUnitBaseDir(svc, "/tmp/scratch")
	require.ErrorContains(t, err, "already runs cacheman for base dir /home/me/.abfs, not /tmp/scratch")

	// The standalone cacheman binary uses --base-dir.
	writeUnit("/bin/cacheman --instance test --base-dir /home/me/.cacheman run --logfile /l")
	require.NoError(t, checkUnitBaseDir(svc, "/home/me/.cacheman"))
	require.Error(t, checkUnitBaseDir(svc, "/tmp/scratch"))

	// A changed binary path alone is fine.
	writeUnit("/usr/bin/abfs --instance test --abfs-base-dir /home/me/.abfs cacheman run --logfile /l")
	require.NoError(t, checkUnitBaseDir(svc, "/home/me/.abfs"))
}
