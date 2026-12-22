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

package oidclogin

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func testLogin(refreshToken string) *Login {
	return &Login{
		Issuer:       testIssuer,
		ClientID:     "abfs",
		RefreshToken: refreshToken,
		IDToken:      "a.b.c",
		Received:     time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
	}
}

func requireFiles(t *testing.T, path string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	require.Equal(t, names, got)
}

func TestLoginFile(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "login.json")
	_, err := Read(path)
	require.ErrorIs(err, fs.ErrNotExist)
	require.ErrorIs(Remove(t.Context(), path), fs.ErrNotExist)

	require.NoError(Save(t.Context(), path, testLogin("1")))
	require.NoError(Save(t.Context(), path, testLogin("2")))
	l, err := Read(path)
	require.NoError(err)
	require.Equal(testLogin("2"), l)
	fi, err := os.Stat(path)
	require.NoError(err)
	require.Equal(os.FileMode(0600), fi.Mode())
	requireFiles(t, path, "login.json", "login.json.lock")

	require.NoError(os.WriteFile(tempFile(path), []byte("left behind"), 0600))
	require.NoError(Remove(t.Context(), path))
	requireFiles(t, path, "login.json.lock")

	require.NoError(os.WriteFile(path, []byte(`{"refresh_token":"secret`), 0600))
	_, err = Read(path)
	require.ErrorContains(err, "is not a valid login file")
	require.NotContains(err.Error(), "secret")
}

func TestUpdate(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "login.json")
	_, err := Update(t.Context(), path, func(*Login) (*Login, error) {
		t.Error("there is no login to change")
		return nil, nil
	})
	require.ErrorIs(err, fs.ErrNotExist)
	requireFiles(t, path, "login.json.lock")

	require.NoError(Save(t.Context(), path, testLogin("1")))
	info, err := Update(t.Context(), path, func(old *Login) (*Login, error) {
		require.Equal(testLogin("1"), old)
		return testLogin("22"), nil
	})
	require.NoError(err)
	fi, err := os.Stat(path)
	require.NoError(err)
	require.True(os.SameFile(fi, info))
	require.Equal(fi.ModTime(), info.ModTime())
	require.Equal(fi.Size(), info.Size())

	failed := errors.New("failed")
	for _, changeErr := range []error{nil, failed} {
		info, err = Update(t.Context(), path, func(*Login) (*Login, error) { return nil, changeErr })
		require.Equal(changeErr, err)
		require.Nil(info)
		l, err := Read(path)
		require.NoError(err)
		require.Equal("22", l.RefreshToken)
		requireFiles(t, path, "login.json", "login.json.lock")
	}
}

// A place without room for the new login must show before a refresh token is used.
func TestUpdate_CannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login.json")
	require.NoError(t, Save(t.Context(), path, testLogin("1")))
	require.NoError(t, os.Mkdir(tempFile(path), 0700))
	_, err := Update(t.Context(), path, func(*Login) (*Login, error) {
		t.Error("the new login can't be written")
		return nil, nil
	})
	require.Error(t, err)
}

func TestSaveAndRemoveWaitForUpdate(t *testing.T) {
	for _, tt := range []struct {
		name  string
		write func(ctx context.Context, path string) error
		want  string
	}{
		{name: "save", write: func(ctx context.Context, path string) error { return Save(ctx, path, testLogin("new login")) }, want: "new login"},
		{name: "remove", write: Remove},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				path := filepath.Join(t.TempDir(), "login.json")
				require.NoError(Save(t.Context(), path, testLogin("1")))
				updated := make(chan error, 1)
				go func() {
					_, err := Update(t.Context(), path, func(*Login) (*Login, error) {
						time.Sleep(5 * time.Second)
						return testLogin("old login, refreshed"), nil
					})
					updated <- err
				}()
				synctest.Wait()

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				require.ErrorIs(tt.write(ctx, path), context.DeadlineExceeded)

				require.NoError(tt.write(t.Context(), path))
				require.NoError(<-updated)
				l, err := Read(path)
				if tt.want == "" {
					require.ErrorIs(err, fs.ErrNotExist)
					return
				}
				require.NoError(err)
				require.Equal(tt.want, l.RefreshToken)
			})
		})
	}
}

func TestLoginFormat(t *testing.T) {
	b, err := json.Marshal(testLogin("r"))
	require.NoError(t, err)
	require.JSONEq(t, `{"issuer":"https://login.example.com","client_id":"abfs","refresh_token":"r","id_token":"a.b.c","received":"2026-12-01T08:00:00Z"}`, string(b))
}

func TestCheckWritable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login.json")
	require.NoError(t, CheckWritable(path))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the lock stays")

	require.NoError(t, os.Remove(path+".lock"))
	// Like a file of another user, it can't be opened for writing, not even by root.
	require.NoError(t, os.Mkdir(path+".lock", 0700))
	require.ErrorContains(t, CheckWritable(path), "login.json.lock")
}
