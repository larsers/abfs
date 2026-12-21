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

package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/abfs/shared/remote"
)

const (
	refUserTTL = time.Minute
	// refUserTimeout is for callers that can do without an answer.
	refUserTimeout = 2 * time.Second
)

// refUserAnswer is the last answer of a server.
type refUserAnswer struct {
	name    string
	servers []string
	client  ABFSClient
	time    time.Time
}

// refUser returns the name for the personal refs of this user, or an empty string if the server has
// no roles. With offlineOK, it does not wait for a server that is away. It then returns an older
// answer, or an empty string if there is none.
func (c *CacheMan) refUser(ctx context.Context, offlineOK bool) (string, error) {
	servers := c.config.EffectiveRemoteServers()
	if c.config.RBEAsCAS || len(servers) == 0 {
		return "", nil
	}
	client := c.remoteClient()
	last := c.lastRefUser.Load()
	// Another client has other servers or login settings.
	current := last != nil && last.client == client
	if current && time.Since(last.time) < refUserTTL {
		return last.name, nil
	}

	name, err := c.askRefUser(ctx, client, offlineOK)
	switch {
	case err == nil:
		c.lastRefUser.Store(&refUserAnswer{name: name, servers: servers, client: client, time: time.Now()})
		return name, nil
	case !offlineOK:
		return "", err
	case current:
		return last.name, nil
	case last != nil && last.name != "" && slices.Equal(last.servers, servers):
		c.printer.Printf("no answer about the name of this user, so the records of a new mount and the ref of a snapshot go to the OS user, and the server refuses them: %v\n", err)
	}
	return "", nil
}

func (c *CacheMan) askRefUser(ctx context.Context, client ABFSClient, offlineOK bool) (string, error) {
	if _, ok := client.(*localOnlyClient); ok {
		return "", errors.New("cacheman has not connected to the server yet")
	}
	if !offlineOK {
		return remote.RefUser(ctx, client)
	}
	if !c.serverReachable.Load() {
		return "", errors.New("the server failed the last health check")
	}
	ctx, cancel := context.WithTimeout(ctx, refUserTimeout)
	defer cancel()
	return remote.RefUser(ctx, client)
}
