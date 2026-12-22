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

package filesystem

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/ninja-go/xxmap"
	"golang.org/x/sync/singleflight"

	"github.com/google/abfs/shared/boundedcache"
	"github.com/google/abfs/shared/entities"
)

const (
	// maxPairMemory limits the memory of the pairs, which is about pairCost bytes for each one in both directions. A
	// dropped pair costs a rehash of the blob or an upload by the client.
	maxPairMemory = 256 << 20
	pairCost      = 384
	// learnedPairTTL is how long a pair from a stored result, or of a blob that a client uploaded, stands for a blob that
	// the server has. The server keeps the outputs of a result for the retention time of the garbage collector (720 hours
	// by default) after a lookup of its key, and cacheman answers lookups from its copy of the map rows for up to 8 hours.
	// After a day the client uploads the blob again, in case the server deleted it.
	learnedPairTTL = 24 * time.Hour
)

// HashPair names one content by both of its hashes.
type HashPair struct {
	SHA256 entities.SHA256
	Hash   entities.Hash
	Size   int64
}

var emptyPair = HashPair{SHA256: sha256.Sum256(nil), Hash: entities.EmptyFileHash}

// HashPairs holds the pairs that a mount used last, up to maxPairMemory. A new pair is always made from the stored blob
// of a Git hash and never from a path, because the file could change in between.
type HashPairs struct {
	store entities.BlobStore
	// digestMap has the hashes of all source files, also of those that nobody asked for. It has no sizes.
	digestMap xxmap.StringMap[entities.SHA256]
	making    singleflight.Group
	now       func() time.Time

	// mu makes the two directions change together.
	mu       sync.Mutex
	byHash   *boundedcache.Cache[entities.Hash, knownPair]
	bySHA256 map[entities.SHA256]entities.Hash
}

type knownPair struct {
	sha256 entities.SHA256
	size   int64
	// expires is zero for a pair that the mount made itself.
	expires time.Time
}

// NewHashPairs knows the pair of the empty blob, which clients use without sending it.
func NewHashPairs(store entities.BlobStore, digestMap xxmap.StringMap[entities.SHA256]) *HashPairs {
	return newHashPairs(store, digestMap, maxPairMemory)
}

func newHashPairs(store entities.BlobStore, digestMap xxmap.StringMap[entities.SHA256], maxMemory int64) *HashPairs {
	p := &HashPairs{
		store:     store,
		digestMap: digestMap,
		now:       time.Now,
		byHash:    boundedcache.New[entities.Hash, knownPair](0, maxMemory),
		bySHA256:  make(map[entities.SHA256]entities.Hash),
	}
	// The cache calls it with the lock of p held, since all changes of the cache are made with it.
	p.byHash.OnDrop(func(hash entities.Hash, known knownPair) {
		if p.bySHA256[known.sha256] == hash {
			delete(p.bySHA256, known.sha256)
		}
	})
	return p
}

func (p *HashPairs) ByHash(hash entities.Hash) (HashPair, bool) {
	if hash == emptyPair.Hash {
		return emptyPair, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	known, ok := p.get(hash)
	return HashPair{SHA256: known.sha256, Hash: hash, Size: known.size}, ok
}

func (p *HashPairs) BySHA256(sha entities.SHA256) (HashPair, bool) {
	if sha == emptyPair.SHA256 {
		return emptyPair, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	hash, ok := p.bySHA256[sha]
	if !ok {
		return HashPair{}, false
	}
	known, ok := p.get(hash)
	return HashPair{SHA256: sha, Hash: hash, Size: known.size}, ok
}

// get returns a pair that has not expired. The caller holds the lock.
func (p *HashPairs) get(hash entities.Hash) (knownPair, bool) {
	known, ok := p.byHash.Get(hash)
	if ok && !known.expires.IsZero() && !p.now().Before(known.expires) {
		p.remove(hash, known)
		return knownPair{}, false
	}
	return known, ok
}

// remove removes a pair. The caller holds the lock.
func (p *HashPairs) remove(hash entities.Hash, known knownPair) {
	p.byHash.Remove(hash)
	if p.bySHA256[known.sha256] == hash {
		delete(p.bySHA256, known.sha256)
	}
}

// KnownSHA256 returns the SHA-256 of a Git hash if no content has to be read for it, also for source files that were not
// used yet. Otherwise it returns zero.
func (p *HashPairs) KnownSHA256(hash entities.Hash) entities.SHA256 {
	if pair, ok := p.ByHash(hash); ok {
		return pair.SHA256
	}
	return p.digestMap.Get(hash.String())
}

// Add adds pairs that someone else made from the content, such as the outputs of a stored result. They expire after
// learnedPairTTL. Add adds none of them if one contradicts a known one or another one of them.
func (p *HashPairs) Add(pairs ...HashPair) error {
	return p.add(p.now().Add(learnedPairTTL), pairs...)
}

// add adds pairs that expire at expires, or never if it is zero. A pair that does not expire is not replaced by one that
// does.
func (p *HashPairs) add(expires time.Time, pairs ...HashPair) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var added []HashPair
	for _, pair := range pairs {
		known, ok, err := p.check(pair)
		if err != nil {
			for _, a := range added {
				p.remove(a.Hash, knownPair{sha256: a.SHA256})
			}
			return err
		}
		if pair.Hash == emptyPair.Hash || ok && (known.expires.IsZero() || !expires.IsZero() && !known.expires.Before(expires)) {
			continue
		}
		p.byHash.Add(pair.Hash, knownPair{sha256: pair.SHA256, size: pair.Size, expires: expires}, pairCost)
		p.bySHA256[pair.SHA256] = pair.Hash
		if !ok {
			added = append(added, pair)
		}
	}
	return nil
}

// check returns the known pair of the Git hash, and fails if the pair contradicts a known one. The caller holds the lock.
func (p *HashPairs) check(pair HashPair) (knownPair, bool, error) {
	if pair.Hash.IsZero() || pair.SHA256.IsZero() || pair.Size < 0 {
		return knownPair{}, false, fmt.Errorf("invalid hash pair %s %s size=%d", pair.Hash, pair.SHA256, pair.Size)
	}
	known, hasHash := p.get(pair.Hash)
	if pair.Hash == emptyPair.Hash {
		known, hasHash = knownPair{sha256: emptyPair.SHA256}, true
	}
	if hasHash && (known.sha256 != pair.SHA256 || known.size != pair.Size) {
		return knownPair{}, false, fmt.Errorf("hash %s belongs to %s size=%d, not to %s size=%d", pair.Hash, known.sha256, known.size, pair.SHA256, pair.Size)
	}
	hash, ok := p.bySHA256[pair.SHA256]
	if pair.SHA256 == emptyPair.SHA256 {
		hash, ok = emptyPair.Hash, true
	} else if ok {
		_, ok = p.get(hash)
	}
	if ok && hash != pair.Hash {
		return knownPair{}, false, fmt.Errorf("sha256 %s belongs to %s, not to %s", pair.SHA256, hash, pair.Hash)
	}
	return known, hasHash, nil
}

// Make returns the pair of a Git hash and reads the blob if the pair is not known yet.
func (p *HashPairs) Make(ctx context.Context, hash entities.Hash) (HashPair, error) {
	if pair, ok := p.ByHash(hash); ok {
		return pair, nil
	}
	pair, err, _ := p.making.Do(hash.String(), func() (any, error) {
		if pair, ok := p.ByHash(hash); ok {
			return pair, nil
		}
		// Others can wait for the same pair, so it must not depend on the first caller.
		pair, err := p.hashBlob(context.WithoutCancel(ctx), hash)
		if err != nil {
			return HashPair{}, fmt.Errorf("failed to hash blob %s: %w", hash, err)
		}
		return pair, p.add(time.Time{}, pair)
	})
	if err != nil {
		return HashPair{}, err
	}
	return pair.(HashPair), nil
}

// MakeUploaded is Make for a blob that a client uploaded and the mount stored. Only cacheman and the server keep it, so
// its pair expires as one from a stored result does, unless the mount made the pair from a file of its own.
func (p *HashPairs) MakeUploaded(ctx context.Context, hash entities.Hash) (HashPair, error) {
	pair, ok := p.ByHash(hash)
	if !ok {
		var err error
		if pair, err = p.hashBlob(ctx, hash); err != nil {
			return HashPair{}, fmt.Errorf("failed to hash blob %s: %w", hash, err)
		}
	}
	return pair, p.Add(pair)
}

func (p *HashPairs) hashBlob(ctx context.Context, hash entities.Hash) (_ HashPair, retErr error) {
	blob, err := p.store.OpenBlob(ctx, hash)
	if err != nil {
		return HashPair{}, err
	}
	defer entities.CloseErrCheck(blob, &retErr)

	hasher := sha256.New()
	size, err := io.Copy(hasher, blob)
	if err != nil {
		return HashPair{}, err
	}
	return HashPair{SHA256: entities.SHA256(hasher.Sum(nil)), Hash: hash, Size: size}, nil
}

// makeSized is Make for a file whose size is known, which saves reading a blob that is in the digest maps.
func (p *HashPairs) makeSized(ctx context.Context, hash entities.Hash, size int64) (HashPair, error) {
	if pair, ok := p.ByHash(hash); ok {
		return pair, nil
	}
	if sha := p.digestMap.Get(hash.String()); !sha.IsZero() {
		pair := HashPair{SHA256: sha, Hash: hash, Size: size}
		return pair, p.add(time.Time{}, pair)
	}
	return p.Make(ctx, hash)
}

func (m *CasfsMount) HashPairs() *HashPairs {
	return m.pairs
}
