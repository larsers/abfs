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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/spf13/pflag"
	"golang.org/x/oauth2"
	"golang.org/x/term"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/oidclogin"
	abfsclient "github.com/google/abfs/shared/remote/grpc/client"
)

const (
	// defaultPort is part of the redirect address that administrators register at their login service.
	defaultPort = 8917

	loginTimeout = 10 * time.Minute
	// requestTimeout is for each question to the login service or the ABFS server.
	requestTimeout = 15 * time.Second
	// fileTimeout is longer than a refresh of the login by another process, which locks the file.
	fileTimeout = 30 * time.Second
)

type loginCmd struct {
	*root.RootCmd
	*cmd.ConfigProvider
	port uint16
}

func NewCmd(rootCmd *root.RootCmd) *loginCmd {
	return &loginCmd{RootCmd: rootCmd}
}

func (c *loginCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "login",
		Usage: "[--port <port>]",
		Desc: `Log in at the login service of your company

This is for auth-type oidc. The login is saved for all commands, mounts and the cacheman of this instance.
For a Google account, run "gcloud auth application-default login" instead.`,
	}
}

func (c *loginCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.Uint16Var(&c.port, "port", defaultPort, "The local port that receives the login from the browser. The login service must know http://localhost:<port>/ as a redirect address of ABFS")
}

func (c *loginCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	if c.port == 0 {
		return clierr.CLIErr("--port must be from 1 to 65535.")
	}
	if err := checkSettings(c.Instance); err != nil {
		return err
	}

	if err := oidclogin.CheckWritable(c.Config.LoginFile); err != nil {
		return clierr.CLIErr("The login can't be saved: %v\nIf the file belongs to another user, for example after a command with sudo, delete it.", err)
	}

	f := &flow{
		issuer:      c.Config.OIDCIssuer,
		clientID:    c.Config.OIDCClientID,
		file:        c.Config.LoginFile,
		commandLine: c.Instance.CommandLine,
		port:        int(c.port),
		openBrowser: openBrowser,
		whoAmI:      c.whoAmI,
		timeout:     loginTimeout,
		out:         os.Stdout,
	}
	f.listeners, f.listenErr = listen(int(c.port))
	if term.IsTerminal(int(os.Stdin.Fd())) {
		f.openTerminal = func() (*terminal, error) { return newTerminal(os.Stdin) }
	}
	return f.run(ctx)
}

// checkSettings returns an error if a login is not possible or would not be used.
func checkSettings(inst *instance.Instance) error {
	config := inst.Config
	// Without this check, the login would fail only when it is saved.
	if _, err := os.Stat(inst.Dir); errors.Is(err, fs.ErrNotExist) {
		return clierr.CLIErr("The instance %q does not exist yet. Run %q first, with the settings from your administrator.",
			inst.Name, inst.CommandLine("init"))
	}
	switch config.AuthType {
	case instance.AuthTypeOIDC:
	case instance.AuthTypeGCPUser:
		return clierr.CLIErr(`This instance uses Google accounts (auth-type gcpuser). Run "gcloud auth application-default login" instead.`)
	case instance.AuthTypeGCPSA:
		return clierr.CLIErr("This instance uses a service account (auth-type gcpsa), so there is no login for a person.")
	default:
		return clierr.CLIErr("This instance has no login service (auth-type %s). If your administrator gave you the settings of one, run %q first.",
			config.AuthType, inst.CommandLine("--auth-type oidc --oidc-issuer <URL> --oidc-client-id <ID> config -w"))
	}
	for _, setting := range []struct{ name, value string }{
		{"oidc-issuer", config.OIDCIssuer},
		{"oidc-client-id", config.OIDCClientID},
	} {
		if setting.value == "" {
			return clierr.CLIErr("The setting %s is missing. Ask your administrator for the value, then run %q.",
				setting.name, inst.CommandLine("--"+setting.name+" <value> config -w"))
		}
	}
	return nil
}

// caller is who the ABFS server takes a user for.
type caller struct {
	Email string `json:"email"`
	// EmailVerified is false if the server does not check logins.
	EmailVerified bool     `json:"email_verified"`
	Roles         []string `json:"roles"`
}

type staticToken string

func (t staticToken) Token(context.Context) (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: string(t), TokenType: "Bearer"}, nil
}

// whoAmI asks the server with a token that is not saved yet.
func (c *loginCmd) whoAmI(ctx context.Context, idToken string) (*caller, error) {
	servers := c.Config.EffectiveRemoteServers()
	if len(servers) == 0 {
		return nil, errors.New("the setting remote-servers is empty or local-only is set")
	}
	client, err := abfsclient.NewABFSClient(&abfsclient.ABFSClientOpts{
		Servers:     servers,
		AuthInfo:    c.Config.GetAuthInfo(),
		TokenSource: staticToken(idToken),
		// It would hide whether the server refused the login.
		SkipHealthCheck: true,
	})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	reply, err := client.WhoAmI(ctx)
	if err != nil {
		return nil, err
	}
	who := new(caller)
	if err := json.Unmarshal([]byte(reply), who); err != nil {
		return nil, fmt.Errorf("failed to decode the reply of WhoAmI: %w", err)
	}
	return who, nil
}

type logoutCmd struct {
	*root.RootCmd
	*cmd.ConfigProvider
}

func NewLogoutCmd(rootCmd *root.RootCmd) *logoutCmd {
	return &logoutCmd{RootCmd: rootCmd}
}

func (c *logoutCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name: "logout",
		Desc: `Delete the login that "abfs login" saved

This does not end the session of your browser at the login service.`,
	}
}

func (c *logoutCmd) RegisterFlags(fl *pflag.FlagSet) {}

func (c *logoutCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	return logout(ctx, c.Config)
}

func logout(ctx context.Context, config *instance.Config) error {
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	err := oidclogin.Remove(ctx, config.LoginFile)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Println("There is no login to delete.")
		if config.AuthType == instance.AuthTypeGCPUser {
			fmt.Println(`This instance uses your Google login. To delete that, run "gcloud auth application-default revoke".`)
		}
		return nil
	}
	if err != nil {
		return clierr.CLIErr("Failed to delete the login: %v", err)
	}
	fmt.Println("Logged out. Your browser can still be logged in at the login service.")
	return nil
}
