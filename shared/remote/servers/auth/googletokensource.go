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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	cloudauth "cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/credentials/idtoken"
	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/grpc/codes"

	"github.com/google/abfs/shared/instance"
)

const (
	credentialsEnv = "GOOGLE_APPLICATION_CREDENTIALS"
	loginCommand   = `Run "gcloud auth application-default login".`
	// programTimeout is the default of the library for a credentials program.
	programTimeout = 30 * time.Second
)

type TokenSource interface {
	// Token returns a token that is valid now. It waits for one until ctx is done. The code of an error is
	// Unauthenticated if the login has ended, is missing or can't be used, and Unavailable if a new try can help.
	Token(ctx context.Context) (*oauth2.Token, error)
}

// GenerateTokenSource returns the token source for authInfo, or nil if it needs none. It does not check the
// login, so that a client can be created before the login or the network is there.
func GenerateTokenSource(authInfo instance.AuthInfo) (TokenSource, error) {
	switch authInfo.Type {
	case instance.AuthTypeNone:
		return nil, nil
	case instance.AuthTypeGCPUser:
		return newTokenCache(credentialsPath, fetchUserToken), nil
	case instance.AuthTypeGCPSA:
		if authInfo.Audience == "" {
			return nil, errors.New("auth-type gcpsa needs an auth-audience")
		}
		f := &serviceAccountFetcher{audience: authInfo.Audience, onGoogleCloud: onGoogleCloud, timeout: refreshTimeout}
		return newTokenCache(credentialsPath, f.fetch), nil
	case instance.AuthTypeOIDC:
		if err := authInfo.Validate(); err != nil {
			return nil, err
		}
		return newLoginCache(authInfo), nil
	default:
		return nil, fmt.Errorf("invalid auth type: %v", authInfo.Type)
	}
}

// credentialsPath returns the file that the Google libraries read the Application Default Credentials from.
func credentialsPath() string {
	if path := os.Getenv(credentialsEnv); path != "" {
		return path
	}
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	return filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
}

type credentialsFile struct {
	Type              credentials.CredType `json:"type"`
	ImpersonationURL  string               `json:"service_account_impersonation_url"`
	CredentialSource  credentialSource     `json:"credential_source"`
	SourceCredentials struct {
		Type             credentials.CredType `json:"type"`
		CredentialSource credentialSource     `json:"credential_source"`
	} `json:"source_credentials"`
}

type credentialSource struct {
	Executable *struct {
		TimeoutMillis int `json:"timeout_millis"`
	} `json:"executable"`
}

// timeout returns the time that a credentials program can take. It is zero if there is none.
func (s credentialSource) timeout() time.Duration {
	if s.Executable == nil {
		return 0
	}
	if s.Executable.TimeoutMillis == 0 {
		return programTimeout
	}
	return time.Duration(s.Executable.TimeoutMillis) * time.Millisecond
}

func parseCredentials(path string, b []byte) (*credentialsFile, error) {
	f := new(credentialsFile)
	if err := json.Unmarshal(b, f); err != nil {
		// The file can be half written, so this is not final.
		return nil, &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf("%s is not a valid credentials file", path)}
	}
	return f, nil
}

// userLoginError returns an error that a new login fixes.
func userLoginError(problem string) *tokenError {
	msg := problem + " " + loginCommand
	if path := os.Getenv(credentialsEnv); path != "" {
		// gcloud does not write to this file.
		msg += fmt.Sprintf(" %s is set, so %s needs the new login.", credentialsEnv, path)
	}
	return &tokenError{code: codes.Unauthenticated, msg: msg, final: true}
}

// fetchUserToken gets an ID token for the login of a person with gcloud. The library supports this only for
// service accounts.
func fetchUserToken(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	path := credentialsPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", userLoginError("There is no Google login (signing in to Cloud Workstations gives none).")
	}
	if err != nil {
		return "", &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf("failed to read the Google login: %v", err)}
	}
	file, err := parseCredentials(path, b)
	if err != nil {
		return "", err
	}
	if file.Type != credentials.AuthorizedUser {
		return "", &tokenError{code: codes.Unauthenticated, final: true, msg: fmt.Sprintf(
			`auth-type gcpuser can't use the credentials of type %q in %s. Set auth-type to gcpsa, or run "gcloud auth application-default login".`, file.Type, path)}
	}
	creds, err := google.CredentialsFromJSONWithType(ctx, b, google.AuthorizedUser)
	if err != nil {
		return "", &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf("%s is not a valid credentials file", path)}
	}
	token, err := creds.TokenSource.Token()
	if err != nil {
		return "", userTokenError(err)
	}
	idToken, ok := token.Extra("id_token").(string)
	if !ok {
		return "", userLoginError("Your Google login has no ID token.")
	}
	return idToken, nil
}

func userTokenError(err error) *tokenError {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) {
		// The library gives an answer that breaks off only as text.
		temporary := isNetworkError(err) || strings.HasPrefix(err.Error(), "oauth2: cannot fetch token: ") //nolint:abfsstyle // see above
		return newTokenError(temporary, fmt.Sprintf("failed to refresh the Google login: %v", err))
	}
	if retrieveErr.ErrorCode == "invalid_grant" {
		return userLoginError("Your Google login has ended.")
	}
	reason := retrieveErr.Response.Status
	if retrieveErr.ErrorCode != "" {
		reason = strings.TrimSpace(retrieveErr.ErrorCode + " " + retrieveErr.ErrorDescription)
	}
	return newTokenError(isTemporary(retrieveErr.Response.StatusCode), fmt.Sprintf("failed to refresh the Google login: %s", reason))
}

type serviceAccountFetcher struct {
	audience      string
	onGoogleCloud func(ctx context.Context) bool
	// timeout is for the requests. A credentials program gets its own time on top.
	timeout time.Duration
}

func (f *serviceAccountFetcher) fetch(ctx context.Context) (string, error) {
	path := credentialsPath()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.Getenv(credentialsEnv) != "" {
			return "", &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf("failed to read the file in %s: %v", credentialsEnv, err)}
		}
		ctx, cancel := context.WithTimeout(ctx, f.timeout)
		defer cancel()
		return f.fetchFromMetadata(ctx)
	}

	file, err := parseCredentials(path, b)
	if err != nil {
		return "", err
	}
	switch file.Type {
	case credentials.ServiceAccount:
	case credentials.ImpersonatedServiceAccount, credentials.ExternalAccount:
		if file.ImpersonationURL == "" {
			return "", &tokenError{code: codes.Unauthenticated, final: true, msg: fmt.Sprintf(
				`%s names no service account, so Google gives no ID token for it. Create the file again with the --service-account flag of "gcloud iam workload-identity-pools create-cred-config".`, path)}
		}
	case credentials.AuthorizedUser:
		return "", &tokenError{code: codes.Unauthenticated, final: true, msg: fmt.Sprintf(
			"%s has the login of a person, which auth-type gcpsa can't use. Set auth-type to gcpuser, or set %s to the file of a service account.", path, credentialsEnv)}
	default:
		return "", &tokenError{code: codes.Unauthenticated, final: true, msg: fmt.Sprintf(
			"auth-type gcpsa can't use the credentials of type %q in %s. Use a service account key, an impersonated service account or a federation file.", file.Type, path)}
	}

	ctx, cancel := context.WithTimeout(ctx, f.timeout+file.CredentialSource.timeout()+file.SourceCredentials.CredentialSource.timeout())
	defer cancel()
	creds, err := idtoken.NewCredentialsFromJSON(file.Type, b, &idtoken.Options{Audience: f.audience})
	if err != nil {
		return "", serviceAccountError(file, err)
	}
	token, err := creds.Token(ctx)
	if err != nil {
		return "", serviceAccountError(file, err)
	}
	return token.Value, nil
}

// fetchFromMetadata does not use the idtoken package, because that asks only once per process whether it
// runs on Google Cloud. The answer can be wrong while the machine or the pod starts.
func (f *serviceAccountFetcher) fetchFromMetadata(ctx context.Context) (string, error) {
	if !f.onGoogleCloud(ctx) {
		return "", &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf(
			"There are no credentials for a service account. Outside Google Cloud, set %s to a service account key or a federation file.", credentialsEnv)}
	}
	query := url.Values{"audience": {f.audience}, "format": {"full"}}
	token, err := metadata.GetWithContext(ctx, "instance/service-accounts/default/identity?"+query.Encode())
	var notDefined metadata.NotDefinedError
	if errors.As(err, &notDefined) {
		return "", &tokenError{code: codes.Unauthenticated, msg: "The metadata server has no service account for this machine or pod. " +
			"On GKE, link the Kubernetes service account to a Google service account with the annotation iam.gke.io/gcp-service-account. " +
			"On a VM, attach a service account."}
	}
	var metadataErr *metadata.Error
	if errors.As(err, &metadataErr) {
		return "", newTokenError(isTemporary(metadataErr.Code), fmt.Sprintf("the metadata server gave no token: %d %s", metadataErr.Code, strings.TrimSpace(metadataErr.Message)))
	}
	if err != nil {
		return "", newTokenError(true, fmt.Sprintf("failed to get a token from the metadata server: %v", err))
	}
	return token, nil
}

// onGoogleCloud is like metadata.OnGCE, but does not keep the answer.
func onGoogleCloud(ctx context.Context) bool {
	// With this name, a failed probe only means that the metadata server is not ready.
	b, _ := os.ReadFile("/sys/class/dmi/id/product_name")
	if name := strings.TrimSpace(string(b)); name == "Google" || name == "Google Compute Engine" {
		return true
	}
	return metadata.NewWithOptions(&metadata.Options{UseDefaultClient: true}).OnGCEWithContext(ctx)
}

var (
	// The library gives the status of a refused request only as text.
	statusCodeText = regexp.MustCompile(`status code (\d{3})`)
	// The library appends the output of the credentials program, which can have a token.
	programOutput = regexp.MustCompile(`(?s)(unable to parse "[^"]*"):.*`)
	// The library starts its own errors with one of these.
	libraryError = regexp.MustCompile(`^(auth|credentials|externalaccount|impersonate|jwt): `)
)

func serviceAccountError(file *credentialsFile, err error) *tokenError {
	switch file.SourceCredentials.Type {
	case credentials.AuthorizedUser, credentials.ExternalAccountAuthorizedUser:
		// A person logged in and impersonates the service account.
		if strings.Contains(err.Error(), "invalid_grant") { //nolint:abfsstyle // the library gives it only as text
			account, _, _ := strings.Cut(filepath.Base(file.ImpersonationURL), ":")
			var loginConfig string
			if file.SourceCredentials.Type == credentials.ExternalAccountAuthorizedUser {
				// Without it, gcloud asks for a Google account.
				loginConfig = " --login-config=<login configuration file>"
			}
			return &tokenError{code: codes.Unauthenticated, final: true, msg: fmt.Sprintf(
				`Your Google login has ended. Run "gcloud auth application-default login%s --impersonate-service-account=%s".`, loginConfig, account)}
		}
	}
	temporary := isNetworkError(err)
	var authErr *cloudauth.Error
	if errors.As(err, &authErr) && authErr.Response != nil {
		temporary = isTemporary(authErr.Response.StatusCode)
	} else if m := statusCodeText.FindStringSubmatch(err.Error()); m != nil {
		code, _ := strconv.Atoi(m[1])
		temporary = isTemporary(code)
	}
	msg := programOutput.ReplaceAllString(err.Error(), "$1")
	return newTokenError(temporary, "failed to get a token for the service account: "+msg)
}

func newTokenError(temporary bool, msg string) *tokenError {
	if temporary {
		return &tokenError{code: codes.Unavailable, msg: msg}
	}
	return &tokenError{code: codes.Unauthenticated, msg: msg}
}

func isTemporary(httpStatus int) bool {
	return httpStatus >= 500 || httpStatus == http.StatusRequestTimeout || httpStatus == http.StatusTooManyRequests
}

// isNetworkError reports whether err says that a service gave no answer. A proxy or a wrong certificate can
// be the reason too.
func isNetworkError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	if errors.As(err, &opErr) || errors.As(err, &dnsErr) {
		return true
	}
	// The library gets the token of the source inside the request for the service account. An error of the
	// source, for example of a credentials program, is then in the url.Error of a request that was never sent.
	var urlErr *url.Error
	for cause := err; errors.As(cause, &urlErr); {
		cause = urlErr.Err
	}
	return urlErr != nil && urlErr.Op != "parse" && !libraryError.MatchString(urlErr.Err.Error())
}
