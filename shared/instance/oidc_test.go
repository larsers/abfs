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
