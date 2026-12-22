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

// Package credentialhelper gives the login of ABFS to other clients of the server, such as Bazel and
// Buildbarn. They run a program with the only argument "get", so abfs does this under a second name.
package credentialhelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote/servers/auth"
)

const (
	// Name is the file name of abfs for this purpose.
	Name = "abfs-credential-helper"

	// expiryMargin keeps clients from using a token that ends while the call is on its way.
	expiryMargin = time.Minute
	// minCacheTime keeps clients from running the helper for each call when the token is about to end.
	minCacheTime = 5 * time.Second
)

type request struct {
	URI string `json:"uri"`
}

type response struct {
	Headers map[string][]string `json:"headers"`
	// Expires is in UTC and has no fractions of a second, because Bazel doesn't read them. Without it,
	// Buildbarn never asks again.
	Expires string `json:"expires"`
}

// Main runs the helper and returns the exit code.
func Main() int {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", Name, err)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 || args[0] != "get" {
		return errors.New(`the only command is "get", which programs such as Bazel use`)
	}
	inst := root.NewRootCommand().ResolveInstance()
	// Without a config that it can read, the instance has the defaults, which have no login.
	if _, err := instance.ReadConfig[*instance.ConfigOptional](inst.ConfigFile); entities.IsNotExist(err) {
		return fmt.Errorf("the ABFS instance has no config file %s, run %q or set ABFS_BASE_DIR and ABFS_INSTANCE", inst.ConfigFile, inst.CommandLine("init"))
	} else if err != nil {
		return err
	}
	return get(ctx, in, out, inst.Config.GetAuthInfo())
}

func get(ctx context.Context, in io.Reader, out io.Writer, authInfo instance.AuthInfo) error {
	// The login is the same for each URI, but some clients fail if nobody reads their request.
	if err := json.NewDecoder(in).Decode(&request{}); err != nil {
		return fmt.Errorf("failed to read the request: %w", err)
	}
	if authInfo.Type == instance.AuthTypeOIDC {
		// Bazel sends SIGTERM to a slow helper. During a refresh, the login would be lost with the new
		// refresh token. The token source limits its own time.
		signal.Ignore(os.Interrupt, syscall.SIGTERM)
	}

	source, err := auth.GenerateTokenSource(authInfo)
	if err != nil {
		return err
	}
	resp := response{Headers: map[string][]string{}}
	expires := time.Now().Add(expiryMargin)
	if source != nil {
		token, err := source.Token(ctx)
		if err != nil {
			return err
		}
		resp.Headers["authorization"] = []string{"Bearer " + token.AccessToken}
		expires = cacheUntil(token.Expiry, time.Now())
	}
	resp.Expires = expires.UTC().Format(time.RFC3339)
	return json.NewEncoder(out).Encode(resp)
}

// cacheUntil returns until when a client can use a token before it asks again.
func cacheUntil(expiry, now time.Time) time.Time {
	left := expiry.Sub(now)
	return now.Add(max(left-expiryMargin, left/2, minCacheTime))
}
