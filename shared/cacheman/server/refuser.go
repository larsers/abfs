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
	"strings"
	"time"

	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
)

const (
	refUserTTL = time.Minute
	// refUserTimeout is for callers that can do without an answer.
	refUserTimeout = 2 * time.Second
	refUserPoll    = 20 * time.Millisecond

	userMountRefs = "refs/abfs/mount/user/"
)

// refUserAnswer is the last answer of a server.
type refUserAnswer struct {
	name    string
	servers []string
	client  ABFSClient
	time    time.Time
}

// refUser returns the name for the personal refs of this user, or an empty string if the server has
// no roles. With offlineOK, it waits for at most refUserTimeout, and not at all if the server is known
// to be away. It then returns an older answer, or an empty string if there is none.
func (c *CacheMan) refUser(ctx context.Context, offlineOK bool) (string, error) {
	servers := c.config.EffectiveRemoteServers()
	if c.config.RBEAsCAS || len(servers) == 0 {
		return "", nil
	}
	if offlineOK {
		// Mounts that start together share one question.
		name, _, _ := c.refUserGroup.Do("", func() (any, error) { return c.refUserOffline(servers), nil })
		return name.(string), nil
	}
	client := c.remoteClient()
	// Another client has other servers or login settings.
	if last := c.lastRefUser.Load(); last != nil && last.client == client && time.Since(last.time) < refUserTTL {
		return last.name, nil
	}
	return c.askRefUser(ctx, client, servers)
}

func (c *CacheMan) askRefUser(ctx context.Context, client ABFSClient, servers []string) (string, error) {
	if _, ok := client.(*localOnlyClient); ok {
		return "", errors.New("cacheman has not connected to the server yet")
	}
	name, err := remote.RefUser(ctx, client)
	if err != nil {
		return "", err
	}
	c.lastRefUser.Store(&refUserAnswer{name: name, servers: servers, client: client, time: time.Now()})
	return name, nil
}

// refUserOffline is called by one caller at a time.
func (c *CacheMan) refUserOffline(servers []string) string {
	client := c.remoteClient()
	last := c.lastRefUser.Load()
	current := last != nil && last.client == client
	if current && time.Since(last.time) < refUserTTL {
		return last.name
	}

	ctx, cancel := context.WithTimeout(context.Background(), refUserTimeout)
	defer cancel()
	var name string
	err := errors.New("the server failed the last health check")
	if c.serverReachable.Load() {
		name, err = c.askRefUser(ctx, client, servers)
	} else if !current && c.refUserAsked != client {
		// Cacheman may have started just now, so that no health check has passed yet. A mount keeps its
		// name for good, so this asks once anyway. If the server is away, later mounts don't wait again.
		client = c.connectedClient(ctx)
		c.refUserAsked = client
		name, err = c.askRefUser(ctx, client, servers)
	}
	switch {
	case err == nil:
		return name
	case current:
		return last.name
	case last != nil && last.name != "" && slices.Equal(last.servers, servers):
		c.printer.Printf("no answer about the name of this user, so the records of a new mount and the ref of a snapshot go to the OS user, and the server refuses them: %v\n", err)
	}
	return ""
}

// connectedClient waits for the client that cacheman creates after its start, or until ctx is done.
func (c *CacheMan) connectedClient(ctx context.Context) ABFSClient {
	for {
		client := c.remoteClient()
		if _, ok := client.(*localOnlyClient); !ok {
			return client
		}
		select {
		case <-ctx.Done():
			return client
		case <-time.After(refUserPoll):
		}
	}
}

// refusedMountCallbacks returns the callback for an update of refs that can have the record of a mount.
// The mount itself does not see the refusal, because it does not wait for the update.
func (c *CacheMan) refusedMountCallbacks(refs []entities.RefHash) []dagsync.Callback {
	i := slices.IndexFunc(refs, func(rh entities.RefHash) bool { return strings.HasPrefix(rh.Ref, userMountRefs) })
	if i < 0 {
		return nil
	}
	return []dagsync.Callback{func(err error) {
		if abfsgrpc.IsAccessRefusal(err) {
			c.logMisnamedMount(refs[i].Ref, err)
		}
	}}
}

// logMisnamedMount logs once per mount that its record is not below the name of this user, for example
// because the server did not answer in time when it was mounted.
func (c *CacheMan) logMisnamedMount(ref string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), refUserTimeout)
	defer cancel()
	name, nameErr := c.refUser(ctx, false)
	if nameErr != nil || name == "" || strings.HasPrefix(ref, userMountRefs+name+"/") {
		return
	}
	if _, logged := c.misnamedMounts.LoadOrStore(ref, true); logged {
		return
	}
	c.printer.Printf("The server refused the record %s of a mount, because the name of this user is %s. The server GC may remove files that the mount needs. Unmount it and mount it again: %v\n", ref, name, err)
}
