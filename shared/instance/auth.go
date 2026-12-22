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
	"errors"
	"fmt"
)

// AuthType is how a client logs in at the server: with a GCP user or service account, or at an OpenID
// Connect login service. This can move to a plugin based solution in the future if required to enable
// users to extend.
type AuthType string
type AuthInfo struct {
	Type       AuthType
	Audience   string
	RootCAFile string
	// TLSServerName is the name to expect in the server certificate, if not the host dialed.
	TLSServerName string
	// OIDCIssuer, OIDCClientID and LoginFile are for AuthTypeOIDC.
	OIDCIssuer   string
	OIDCClientID string
	LoginFile    string
	DisableTLS   bool
}

// Validate returns an error if a setting for AuthTypeOIDC is missing.
func (i AuthInfo) Validate() error {
	if i.Type != AuthTypeOIDC {
		return nil
	}
	if i.OIDCIssuer == "" {
		return errors.New("auth-type oidc needs the URL of the login service. Use the --oidc-issuer flag or the 'oidc-issuer' field in the config file")
	}
	if i.OIDCClientID == "" {
		return errors.New("auth-type oidc needs the ID that the login service gave to ABFS. Use the --oidc-client-id flag or the 'oidc-client-id' field in the config file")
	}
	return nil
}

const (
	AuthTypeNone    AuthType = "none"
	AuthTypeGCPUser AuthType = "gcpuser"
	AuthTypeGCPSA   AuthType = "gcpsa"
	AuthTypeOIDC    AuthType = "oidc"
)

func (t *AuthType) Set(value string) error {
	switch AuthType(value) {
	case AuthTypeNone:
		*t = AuthTypeNone
	case AuthTypeGCPUser:
		*t = AuthTypeGCPUser
	case AuthTypeGCPSA:
		*t = AuthTypeGCPSA
	case AuthTypeOIDC:
		*t = AuthTypeOIDC
	default:
		return errors.New("invalid auth type")
	}
	return nil
}
func (t *AuthType) String() string {
	return string(*t)
}

func (t *AuthType) Type() string {
	return "AuthType"
}

func AuthTypes() string {
	return fmt.Sprintf("%s,%s,%s,%s", AuthTypeNone, AuthTypeGCPUser, AuthTypeGCPSA, AuthTypeOIDC)
}

func (AuthType) EnumValues() [][2]string {
	return [][2]string{
		{string(AuthTypeNone), "No authentication"},
		{string(AuthTypeGCPUser), "GCP user authentication (gcloud)"},
		{string(AuthTypeGCPSA), "GCP service account authentication"},
		{string(AuthTypeOIDC), "Company login service (abfs login)"},
	}
}

func CreateAuthInfo(authType AuthType, authAudience string, rootCAFile string, disableTLS bool) AuthInfo {
	return AuthInfo{
		Type:       authType,
		Audience:   authAudience,
		RootCAFile: rootCAFile,
		DisableTLS: disableTLS,
	}
}
