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

// Package oidclogin keeps the login of a person at an OpenID Connect service in a file that several
// processes share.
package oidclogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"github.com/google/abfs/shared/entities"
)

const lockRetryDelay = 50 * time.Millisecond

// Login is the content of the login file.
type Login struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	// RefreshToken is empty if the login ends with the ID token.
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token"`
	// Received is the local time when the ID token came.
	Received time.Time `json:"received"`
}

// Read returns the login in the file. The error is fs.ErrNotExist if there is none.
func Read(path string) (*Login, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	l := new(Login)
	if err := json.Unmarshal(b, l); err != nil {
		return nil, fmt.Errorf("%s is not a valid login file: %w", path, err)
	}
	return l, nil
}

// Save replaces the login. It waits for a refresh that is running, until ctx is done.
func Save(ctx context.Context, path string, l *Login) (retErr error) {
	lock, err := lockLogin(ctx, path)
	if err != nil {
		return err
	}
	defer entities.CloseErrCheck(lock, &retErr)
	_, err = replace(path, l)
	return err
}

// Remove deletes the login, and waits like Save. It returns fs.ErrNotExist if there is none.
func Remove(ctx context.Context, path string) (retErr error) {
	lock, err := lockLogin(ctx, path)
	if err != nil {
		return err
	}
	defer entities.CloseErrCheck(lock, &retErr)
	// A process that died can have left this one behind.
	if err := os.Remove(tempFile(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Remove(path)
}

// Update replaces the login with the result of change, and waits like Save. No other process can change
// the login while change runs. If the result is nil, the file stays as it is and the returned FileInfo is
// nil. Otherwise that describes the new file, also if another process has replaced it since.
func Update(ctx context.Context, path string, change func(*Login) (*Login, error)) (info fs.FileInfo, retErr error) {
	lock, err := lockLogin(ctx, path)
	if err != nil {
		return nil, err
	}
	defer entities.CloseErrCheck(lock, &retErr)
	old, err := Read(path)
	if err != nil {
		return nil, err
	}
	// A refresh token often works only once. A full disk has to show before it is used.
	if _, err := write(tempFile(path), old); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tempFile(path)) }()
	l, err := change(old)
	if err != nil || l == nil {
		return nil, err
	}
	return replace(path, l)
}

// CheckWritable returns an error if this user can't change the login, for example because a file belongs to
// another user.
func CheckWritable(path string) error {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := lock.Close(); err != nil {
		return err
	}
	// Not the temporary file of the login, which another process may write now.
	probe, err := os.CreateTemp(filepath.Dir(path), "login-check-")
	if err != nil {
		return err
	}
	_ = probe.Close()
	return os.Remove(probe.Name())
}

func lockLogin(ctx context.Context, path string) (*flock.Flock, error) {
	// The login file itself can't be the lock, because every change replaces it.
	lock := flock.New(path + ".lock")
	if _, err := lock.TryLockContext(ctx, lockRetryDelay); err != nil {
		return nil, fmt.Errorf("failed to lock the login file: %w", err)
	}
	return lock, nil
}

func tempFile(path string) string {
	return path + ".tmp"
}

func replace(path string, l *Login) (fs.FileInfo, error) {
	info, err := write(tempFile(path), l)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tempFile(path), path); err != nil {
		return nil, err
	}
	// After a power failure, the old file could be back, with a refresh token that was used.
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return info, nil
}

func write(path string, l *Login) (info fs.FileInfo, retErr error) {
	b, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer entities.CloseErrCheck(f, &retErr)
	if _, err := f.Write(b); err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	return f.Stat()
}
