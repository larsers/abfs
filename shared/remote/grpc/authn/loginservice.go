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

package authn

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/google/abfs/shared/remote"
)

const loginServiceFormat = "write issuer=https://login.example.com,client-id=<ID of the ABFS application>,domain=example.com"

var domainName = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// LoginService is an OpenID Connect service where the people of a company log in.
type LoginService struct {
	Issuer string
	// ClientID is the ID that the service gave to ABFS.
	ClientID string
	// Domains are the email domains, in lower case, for which the server believes the service.
	Domains []string
}

// ParseLoginServices parses values of the form issuer=<URL>,client-id=<ID>,domain=<domain>, in which
// domain can be repeated.
func ParseLoginServices(values []string) ([]LoginService, error) {
	var services []LoginService
	for _, value := range values {
		service, err := parseLoginService(value)
		if err != nil {
			return nil, fmt.Errorf("invalid value %q: %w", value, err)
		}
		if slices.ContainsFunc(services, func(s LoginService) bool { return s.Issuer == service.Issuer }) {
			return nil, fmt.Errorf("the issuer %q is set twice, use one value with all its domains", service.Issuer)
		}
		services = append(services, service)
	}
	return services, nil
}

func parseLoginService(value string) (LoginService, error) {
	var s LoginService
	for _, setting := range strings.Split(value, ",") {
		key, v, _ := strings.Cut(setting, "=")
		var single *string
		switch key {
		case "issuer":
			single = &s.Issuer
		case "client-id":
			single = &s.ClientID
		case "domain":
			domain := strings.ToLower(v)
			if !domainName.MatchString(domain) {
				return s, fmt.Errorf("%q is not a domain such as example.com", v)
			}
			s.Domains = append(s.Domains, domain)
			continue
		default:
			return s, fmt.Errorf("unknown setting %q, %s", setting, loginServiceFormat)
		}
		if v == "" || v != strings.TrimSpace(v) {
			return s, fmt.Errorf("%s is empty or has spaces around it", key)
		}
		if *single != "" {
			return s, fmt.Errorf("%s is set twice, use the flag again for another login service", key)
		}
		*single = v
	}
	for _, setting := range []struct {
		key     string
		missing bool
	}{{"issuer", s.Issuer == ""}, {"client-id", s.ClientID == ""}, {"domain", len(s.Domains) == 0}} {
		if setting.missing {
			return s, fmt.Errorf("%s is missing, %s", setting.key, loginServiceFormat)
		}
	}
	return s, checkIssuerURL(s.Issuer)
}

func checkIssuerURL(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil {
		return fmt.Errorf("the issuer is not a URL: %w", err)
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case issuer == "accounts.google.com" || host == "accounts.google.com":
		return errors.New("the server accepts Google accounts without this flag, list the audience of their tokens in --auth-audience")
	case host == "sts.googleapis.com":
		return errors.New("this issuer is not a login service, use --auth-agent-trust-domain to accept Google Cloud agents")
	case u.Scheme != "https" || host == "":
		return fmt.Errorf("the issuer %q is not an https URL", issuer)
	case u.User != nil || strings.ContainsAny(issuer, "?#"):
		return fmt.Errorf("the issuer %q has more than a host and a path, take it from the issuer line in the configuration of the login service", issuer)
	}
	return nil
}

// addLoginService accepts the people who log in at a company login service.
func (a *authenticator) addLoginService(service LoginService, transport http.RoundTripper) {
	d := newDiscovery(service.Issuer, transport)
	a.issuers[service.Issuer] = &issuer{
		url: service.Issuer,
		// Never acceptAny: another application of the company has tokens of the same users.
		audiences: []string{service.ClientID},
		keys:      newKeySet(service.Issuer, d.get, transport, goOIDCAlgs...),
		readAgain: d.readAgain,
		user:      service.user,
	}
	for _, domain := range service.Domains {
		a.companyDomains[domain] = true
	}
}

// user returns the user of a token from the service.
func (s LoginService) user(token *oidc.IDToken, claims map[string]any) (remote.User, error) {
	// The audience alone does not show that the token was made for ABFS, because a service can add the
	// client ID to the tokens of other applications.
	party, ok := claims["azp"]
	if !ok && len(token.Audience) > 1 {
		return remote.User{}, fmt.Errorf("the token is for several applications %q and does not say which one it was issued to (azp claim)", token.Audience)
	}
	if ok && party != s.ClientID {
		return remote.User{}, fmt.Errorf("the token was issued to another application (azp claim %q)", fmt.Sprint(party))
	}
	email, _ := claims["email"].(string)
	if email == "" {
		return remote.User{}, errors.New("missing email claim in token, the account needs an email address at the login service")
	}
	isSpecial := func(r rune) bool { return r <= ' ' || r > '~' }
	name, domain, _ := strings.Cut(strings.ToLower(email), "@")
	if name == "" || strings.ContainsFunc(email, isSpecial) || !slices.Contains(s.Domains, domain) {
		return remote.User{}, fmt.Errorf("the server does not accept the email %q from this login service, because it is not in one of its domains", email)
	}
	// Not every service sends this claim, and some send a text.
	if verified := claims["email_verified"]; verified != nil && verified != true && verified != "true" {
		return remote.User{}, fmt.Errorf("email %q is not verified", email)
	}
	return remote.User{Email: email, HostedDomain: domain}, nil
}
