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
	"fmt"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

const (
	// maxEvidenceSize limits the upload for one log or one failed step. The ninja log of a full build (up to about
	// 50 MB) and the generated inputs of a compile step fit, the inputs of a large link or packaging step do not.
	maxEvidenceSize = 64 << 20
	// maxEvidenceTotalSize limits the upload after one build, because a broken tool can fail hundreds of steps.
	maxEvidenceTotalSize = 1 << 30
	// evidenceUploads is small, so that most of the bandwidth is left for a build that starts next.
	evidenceUploads = 4
)

var errEvidenceTooBig = errors.New("the upload is too big or stays offline")

func (c *CacheMan) handlePushBuildEvidence(w http.ResponseWriter, r *http.Request) {
	var req protocol.PushBuildEvidenceReq
	if !c.ReadJSON(w, r, &req) {
		return
	}
	if c.remoteClient() != nil && !c.noRemotePush() {
		c.startEvidencePush(req.Objects)
	}
	c.WriteJSON(w, r, true)
}

// startEvidencePush uploads the objects in the background, one build after the other.
func (c *CacheMan) startEvidencePush(objects []entities.Hash) {
	c.evidenceLock.Lock()
	previous, done := c.evidenceDone, make(chan struct{})
	c.evidenceDone = done
	c.evidenceLock.Unlock()

	c.activeWorkers.Add(1)
	go func() {
		defer c.activeWorkers.Done()
		defer close(done)
		defer c.logPanic()
		if previous != nil {
			<-previous
		}
		c.pushEvidence(c.serverCtx, objects)
	}()
}

// waitForEvidence waits until the accepted evidence is uploaded, or for the timeout.
func (c *CacheMan) waitForEvidence(timeout time.Duration) {
	c.evidenceLock.Lock()
	done := c.evidenceDone
	c.evidenceLock.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
		c.printer.Printf("The logs and failed steps of a build are still uploading after %v\n", timeout)
	}
}

// evidenceIdle reports whether no evidence is uploading or waiting for that.
func (c *CacheMan) evidenceIdle() bool {
	c.evidenceLock.Lock()
	defer c.evidenceLock.Unlock()
	if c.evidenceDone == nil {
		return true
	}
	select {
	case <-c.evidenceDone:
		return true
	default:
		return false
	}
}

func (c *CacheMan) pushEvidence(ctx context.Context, objects []entities.Hash) {
	client := c.remoteClient()
	if _, ok := client.(*localOnlyClient); ok {
		c.printer.Printf("Left out %d logs and failed steps of a build, because cacheman is not connected to a server\n", len(objects))
		return
	}
	p := &evidencePush{
		c:        c,
		client:   client,
		accessor: &dagSyncObjectAccessor{cache: c.store},
		onServer: make(map[entities.Hash]bool),
	}
	leftOut := 0
	var lastErr error
	for i, h := range objects {
		err := p.push(ctx, h)
		if err == nil {
			continue
		}
		lastErr = fmt.Errorf("%s: %w", h, err)
		var linkErr *remote.ErrObjectLinkValidation
		if errors.Is(err, errEvidenceTooBig) || entities.IsNotExist(err) || errors.As(err, &linkErr) {
			leftOut++
			continue
		}
		// Any other error, such as a server that is down or refuses the upload, would hit the next object too.
		leftOut += len(objects) - i
		break
	}
	if leftOut > 0 {
		c.printer.Printf("Left out %d of %d logs and failed steps of a build, last error: %v\n", leftOut, len(objects), lastErr)
	}
}

// evidencePush uploads the evidence of one build. It does not use dagsync, which retries without end: an
// object that is lost, or that the server refuses, would make every later wait for cacheman fail.
type evidencePush struct {
	c        *CacheMan
	client   ABFSClient
	accessor *dagSyncObjectAccessor
	// onServer has the objects that need no upload.
	onServer map[entities.Hash]bool
	size     uint64
}

type evidenceObject struct {
	request dagsync.Request
	links   []entities.Hash
}

// push uploads an object after everything it links to, or nothing if a part is lost or too big.
func (p *evidencePush) push(ctx context.Context, root entities.Hash) error {
	missing, size, err := p.collect(ctx, root)
	if err != nil {
		return err
	}
	p.size += size

	grp, grpCtx := errgroup.WithContext(ctx)
	grp.SetLimit(evidenceUploads)
	for h, obj := range missing {
		if len(obj.links) == 0 {
			grp.Go(func() error { return p.put(grpCtx, h, obj) })
		}
	}
	if err := grp.Wait(); err != nil {
		return err
	}
	for h, obj := range missing {
		if len(obj.links) == 0 {
			p.onServer[h] = true
		}
	}
	return p.putWithLinks(ctx, root, missing)
}

// collect finds what is missing on the server. It follows the links of the missing objects only, because the
// server has an object only if it has all its links.
func (p *evidencePush) collect(ctx context.Context, root entities.Hash) (missing map[entities.Hash]*evidenceObject, size uint64, err error) {
	missing = make(map[entities.Hash]*evidenceObject)
	level := []entities.Hash{root}
	for len(level) > 0 {
		absent, err := p.absent(ctx, level)
		if err != nil {
			return nil, 0, err
		}
		level = nil
		for _, h := range absent {
			sz, err := p.accessor.ObjectSize(ctx, h)
			if err != nil {
				return nil, 0, err
			}
			size += uint64(sz)
			if p.keptOffline(h, uint64(sz)) || size > maxEvidenceSize || p.size+size > maxEvidenceTotalSize {
				return nil, 0, errEvidenceTooBig
			}
			request := dagsync.NewObjectRequest(h)
			links, err := request.Links(p.accessor)
			if err != nil {
				return nil, 0, err
			}
			missing[h] = &evidenceObject{request: request, links: links}
		}
		for _, h := range absent {
			for _, link := range missing[h].links {
				if missing[link] == nil {
					level = append(level, link)
				}
			}
		}
	}
	return missing, size, nil
}

// absent returns the objects that the server does not have. It asks the server and not the index, which can
// still name objects that the server has removed.
func (p *evidencePush) absent(ctx context.Context, hashes []entities.Hash) ([]entities.Hash, error) {
	var ask []entities.Hash
	seen := make(map[entities.Hash]bool)
	for _, h := range hashes {
		if !h.IsZero() && !seen[h] && !p.onServer[h] {
			seen[h] = true
			ask = append(ask, h)
		}
	}
	if len(ask) == 0 {
		return nil, nil
	}
	headers, err := p.client.Headers(ctx, ask)
	if err != nil {
		return nil, err
	}
	var absent []entities.Hash
	for i, hdr := range headers {
		if hdr.IsEmpty() {
			absent = append(absent, ask[i])
		} else {
			p.onServer[ask[i]] = true
		}
	}
	return absent, nil
}

// keptOffline follows the rules of dagsync for objects that are never uploaded.
func (p *evidencePush) keptOffline(h entities.Hash, size uint64) bool {
	threshold := p.c.config.OfflineThreshold
	if threshold == 0 {
		return false
	}
	if size > threshold {
		return true
	}
	entry := p.c.index.Get(h)
	return entry != nil && entry.Offline
}

func (p *evidencePush) putWithLinks(ctx context.Context, h entities.Hash, missing map[entities.Hash]*evidenceObject) error {
	obj := missing[h]
	if obj == nil || p.onServer[h] {
		return nil
	}
	for _, link := range obj.links {
		if err := p.putWithLinks(ctx, link, missing); err != nil {
			return err
		}
	}
	if err := p.put(ctx, h, obj); err != nil {
		return err
	}
	p.onServer[h] = true
	return nil
}

func (p *evidencePush) put(ctx context.Context, h entities.Hash, obj *evidenceObject) error {
	if err := obj.request.Execute(ctx, p.client, p.accessor); err != nil {
		return err
	}
	if err := p.c.markObjectRemote(h, obj.request.Type()); err != nil {
		p.c.printer.Printf("Unable to mark hash: %s remote, err: %v\n", h, err)
	}
	return nil
}
