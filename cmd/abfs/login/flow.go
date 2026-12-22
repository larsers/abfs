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

package login

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/oidclogin"
)

// flow is one login of a user. The answer of the login service comes from the browser to a local port, or
// the user pastes it, for example when the browser runs on another machine.
type flow struct {
	issuer   string
	clientID string
	// file is where the login is saved.
	file string
	// commandLine returns how the user runs an abfs command for this instance.
	commandLine func(command string) string
	port        int
	// listeners are for the port. If there are none, listenErr is the reason.
	listeners []net.Listener
	listenErr error
	// openTerminal is nil if there is no terminal.
	openTerminal func() (*terminal, error)
	// openBrowser returns false if there is no browser to open.
	openBrowser func(url string) bool
	whoAmI      func(ctx context.Context, idToken string) (*caller, error)
	timeout     time.Duration
	out         io.Writer
}

func (f *flow) run(ctx context.Context) error {
	if len(f.listeners) == 0 && f.openTerminal == nil {
		return clierr.CLIErr("Port %d can't receive the login (%v), and there is no terminal to paste it into. "+
			"Stop the program that uses the port, or run %q in a terminal.", f.port, f.listenErr, f.commandLine("login"))
	}
	service, err := f.discover(ctx)
	if err != nil {
		return err
	}

	config := &oauth2.Config{
		ClientID:    f.clientID,
		Endpoint:    oauth2.Endpoint{AuthURL: service.AuthURL, TokenURL: service.TokenURL, AuthStyle: oauth2.AuthStyleInParams},
		RedirectURL: f.redirectURL(),
		Scopes:      []string{oidc.ScopeOpenID, "email", oidc.ScopeOfflineAccess},
	}
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	loginURL := config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	f.explain(loginURL, f.openBrowser(loginURL))

	code, err := f.waitForCode(ctx, state)
	if err != nil {
		return err
	}
	login, claims, err := f.exchange(ctx, service, config, code, verifier, nonce)
	if err != nil {
		return err
	}
	return f.finish(ctx, login, claims)
}

func (f *flow) redirectURL() string {
	return fmt.Sprintf("http://localhost:%d/", f.port)
}

func (f *flow) discover(ctx context.Context) (*oidclogin.Service, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	service, err := oidclogin.Discover(ctx, f.issuer)
	if err != nil {
		return nil, clierr.CLIErr("Can't use the login service %s: %v\nCheck the network, and the setting oidc-issuer.", f.issuer, printable(err.Error()))
	}
	return service, nil
}

func (f *flow) explain(loginURL string, opened bool) {
	if opened {
		fmt.Fprintf(f.out, "Log in on the page that opens in your browser. If none opens, open this address:\n\n%s\n\n", loginURL)
	} else {
		fmt.Fprintf(f.out, "Open this address in a browser and log in:\n\n%s\n\n", loginURL)
	}
	switch {
	case len(f.listeners) == 0:
		fmt.Fprintf(f.out, "Port %d can't receive the login (%v). "+
			"After the login, copy the whole address of the page that the browser shows, paste it here and press Enter. "+
			"It starts with %s, and it doesn't matter if the page shows an error.\n\n", f.port, f.listenErr, f.redirectURL())
	case f.openTerminal == nil:
		fmt.Fprint(f.out, "The browser must run on this machine.\n\n")
	default:
		fmt.Fprintf(f.out, "If your browser runs on another machine, it can't open the page after the login. "+
			"Then copy the whole address of that page, paste it here and press Enter. It starts with %s.\n\n", f.redirectURL())
	}
	fmt.Fprintf(f.out, "Waiting up to %d minutes for the login. Press Ctrl+C to cancel.\n", int(f.timeout.Minutes()))
}

// waitForCode returns the code from the first answer to this login.
func (f *flow) waitForCode(ctx context.Context, state string) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	answers := make(chan url.Values, 1)
	server := &http.Server{Handler: &answerHandler{state: state, answers: answers}, ReadHeaderTimeout: requestTimeout}
	defer func() {
		// The browser still has to get its page.
		stopCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_ = server.Shutdown(stopCtx)
		_ = server.Close()
	}()
	for _, l := range f.listeners {
		go func() { _ = server.Serve(l) }()
	}

	var lines <-chan string
	if f.openTerminal != nil {
		t, err := f.openTerminal()
		if err != nil {
			return "", clierr.CLIErr("Failed to prepare the terminal: %v", err)
		}
		// This runs before the server stops, so a second Ctrl+C can't leave the terminal in the wrong mode.
		defer t.restore()
		lines = readLines(waitCtx, t.input)
	}

	for {
		select {
		case answer := <-answers:
			return f.codeOf(answer)
		case line, ok := <-lines:
			if !ok {
				lines = nil
				if len(f.listeners) == 0 {
					return "", clierr.CLIErr("The input ended before the login. Run %q again.", f.commandLine("login"))
				}
				continue
			}
			answer, err := parseAddress(line)
			if err == nil {
				err = checkAnswer(answer, state)
			}
			if errors.Is(err, errOtherLogin) {
				fmt.Fprintln(f.out, "This address is from another login. Log in with the address above, and paste the one that you get then.")
			} else if err != nil {
				fmt.Fprintf(f.out, "This is not the address of the page after the login. It starts with %s and contains \"code=\". Paste it here and press Enter.\n", f.redirectURL())
			} else {
				return f.codeOf(answer)
			}
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", clierr.CLIErr("No login came within %d minutes. Run %q to try again. If the login service showed an error, "+
				"send it to your administrator. The service must know %s as a redirect address of ABFS.", int(f.timeout.Minutes()), f.commandLine("login"), f.redirectURL())
		}
	}
}

func (f *flow) codeOf(answer url.Values) (string, error) {
	if code := answer.Get("code"); code != "" {
		return code, nil
	}
	return "", clierr.CLIErr("The login service refused the login: %s\nRun %q to try again. If this happens again, send this message to your administrator.",
		reason(answer.Get("error"), answer.Get("error_description")), f.commandLine("login"))
}

var (
	errNoAnswer   = errors.New("no answer of a login service")
	errOtherLogin = errors.New("answer to another login")
)

func parseAddress(address string) (url.Values, error) {
	_, query, _ := strings.Cut(address, "?")
	query, _, _ = strings.Cut(query, "#")
	return url.ParseQuery(query)
}

func checkAnswer(answer url.Values, state string) error {
	if answer.Get("code") == "" && answer.Get("error") == "" {
		return errNoAnswer
	}
	if answer.Get("state") != state {
		return errOtherLogin
	}
	return nil
}

// answerHandler receives the answer that the login service sends through the browser.
type answerHandler struct {
	state   string
	answers chan<- url.Values
}

func (h *answerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Only GET is allowed.", http.StatusMethodNotAllowed)
		return
	}
	answer, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil {
		err = checkAnswer(answer, h.state)
	}
	if err != nil {
		http.Error(w, "This page does not belong to the login that is running. Go back to the terminal and open the address that it shows.", http.StatusBadRequest)
		return
	}
	select {
	case h.answers <- answer:
	default:
		// The page was loaded again.
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ABFS got the answer of the login service. Go back to the terminal to see if the login worked. You can close this page.")
}

// exchange gets the tokens for a code and checks them.
func (f *flow) exchange(ctx context.Context, service *oidclogin.Service, config *oauth2.Config, code, verifier, nonce string) (*oidclogin.Login, *oidclogin.Claims, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	token, err := config.Exchange(context.WithValue(ctx, oauth2.HTTPClient, oidclogin.HTTPClient()), code, oauth2.VerifierOption(verifier))
	received := time.Now()
	if err != nil {
		// The description of the service can repeat the code.
		return nil, nil, clierr.CLIErr("The login service gave no token: %s\nRun %q to try again. If this happens again, send this message to your administrator.",
			strings.ReplaceAll(exchangeError(err), code, "..."), f.commandLine("login"))
	}
	idToken, _ := token.Extra("id_token").(string)
	if idToken == "" {
		return nil, nil, clierr.CLIErr("The login service gave no ID token. Your administrator must allow the scope openid for ABFS.")
	}
	claims, err := service.Verify(ctx, f.clientID, idToken)
	if err != nil {
		return nil, nil, clierr.CLIErr("The ID token of the login service can't be used: %v\nCheck the setting oidc-client-id, then run %q again.", printable(err.Error()), f.commandLine("login"))
	}
	if claims.Nonce != nonce {
		return nil, nil, clierr.CLIErr("The ID token of the login service belongs to another login. Run %q again.", f.commandLine("login"))
	}
	if claims.Email == "" {
		return nil, nil, clierr.CLIErr("The login service gave no email address, and the ABFS server needs one. " +
			"Your account must have an email address there, and your administrator must allow the scope email for ABFS.")
	}
	return &oidclogin.Login{
		Issuer:       f.issuer,
		ClientID:     f.clientID,
		RefreshToken: token.RefreshToken,
		IDToken:      idToken,
		Received:     received,
	}, claims, nil
}

// exchangeError leaves out the body of the answer, which the library adds to some errors.
func exchangeError(err error) string {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) {
		return printable(err.Error())
	}
	if retrieveErr.ErrorCode == "" {
		return retrieveErr.Response.Status
	}
	return reason(retrieveErr.ErrorCode, retrieveErr.ErrorDescription)
}

// finish asks the server before it saves the login, so that a refused login does not replace a good one.
func (f *flow) finish(ctx context.Context, login *oidclogin.Login, claims *oidclogin.Claims) error {
	askCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	who, err := f.whoAmI(askCtx, login.IDToken)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if code := status.Code(err); code == codes.Unauthenticated || code == codes.PermissionDenied {
		return clierr.CLIErr("The ABFS server refused the login of %s: %s\nThe login was not saved. Send this message to your administrator.",
			printable(claims.Email), printable(status.Convert(err).Message()))
	}

	saveCtx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	if saveErr := oidclogin.Save(saveCtx, f.file, login); saveErr != nil {
		return clierr.CLIErr("Failed to save the login: %v", saveErr)
	}

	name, roles := claims.Email, ""
	switch {
	case err != nil:
		fmt.Fprintf(f.out, "The login is saved, but the ABFS server did not confirm it: %s\nRun %q to try again.\n",
			printable(status.Convert(err).Message()), f.commandLine("cacheman remote-ok"))
	case !who.EmailVerified:
		fmt.Fprintln(f.out, "The login is saved. The ABFS server does not ask for a login yet, so it did not check this one.")
	default:
		name = who.Email
		if len(who.Roles) > 0 {
			roles = fmt.Sprintf(" (roles: %s)", strings.Join(who.Roles, ", "))
		}
	}
	if login.RefreshToken == "" {
		fmt.Fprintf(f.out, "The login service gave no refresh token, so this login ends at %s. Your administrator can allow refresh tokens for ABFS.\n",
			claims.Expiry.Local().Format("15:04 on 2 January"))
	}
	fmt.Fprintf(f.out, "Logged in as %s%s\n", printable(name), printable(roles))
	return nil
}

// reason formats an OAuth error.
func reason(code, description string) string {
	if description == "" {
		return printable(code)
	}
	return printable(code + ": " + description)
}

// printable removes control characters from the text of a service, because a terminal acts on them.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
