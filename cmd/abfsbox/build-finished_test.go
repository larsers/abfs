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

package main

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
)

func TestPushEvidence(t *testing.T) {
	resp := entities.NewHash("a0423896973644771497bdc03eb99d5281615b51")
	info := &binding.BuildInfo{NinjaRunInfo: []binding.NinjaRunInfo{{NinjaStats: &binding.NinjaStats{
		Failures: []binding.NinjaFailure{{Resp: resp.String()}},
	}}}}

	var got [][]entities.Hash
	push := func(hashes []entities.Hash) error {
		got = append(got, hashes)
		return nil
	}

	// The step failed remotely and passed locally.
	pushEvidence(push, info, false)
	require.Empty(t, got)

	pushEvidence(push, &binding.BuildInfo{}, true)
	require.Empty(t, got)

	pushEvidence(push, info, true)
	require.Equal(t, [][]entities.Hash{{resp}}, got)
}

func TestPushEvidence_OldCacheman(t *testing.T) {
	dir := t.TempDir()
	listener, err := net.Listen("unix", filepath.Join(dir, "http.socket"))
	require.NoError(t, err)
	server := &http.Server{Handler: http.NotFoundHandler()}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	buf := new(bytes.Buffer)
	log.SetOutput(buf)
	defer log.SetOutput(os.Stderr)

	var pushErr error
	pushEvidence(func(hashes []entities.Hash) error {
		pushErr = client.NewHTTPClient(dir).PushBuildEvidence(hashes)
		return pushErr
	}, &binding.BuildInfo{NinjaLog: "a0423896973644771497bdc03eb99d5281615b51"}, true)
	require.ErrorContains(t, pushErr, "404")
	require.Empty(t, buf.String())
}
