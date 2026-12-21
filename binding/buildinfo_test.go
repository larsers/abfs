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

package binding

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func testHash(i int) string {
	return fmt.Sprintf("%040x", i)
}

func TestBuildInfo_Evidence(t *testing.T) {
	failures := func(resps ...string) []NinjaRunInfo {
		stats := &NinjaStats{}
		for _, r := range resps {
			stats.Failures = append(stats.Failures, NinjaFailure{Resp: r})
		}
		return []NinjaRunInfo{{NinjaStats: stats}}
	}

	tests := []struct {
		name string
		info BuildInfo
		want []string
	}{
		{
			name: "empty record",
		},
		{
			name: "logs",
			info: BuildInfo{NinjaLog: testHash(1), WrapLog: testHash(2), CmdMapLog: testHash(3), MismatchesLog: testHash(4)},
			want: []string{testHash(1), testHash(2), testHash(3), testHash(4)},
		},
		{
			name: "failed steps of all runs",
			info: BuildInfo{NinjaRunInfo: append(failures(testHash(1), testHash(2)), failures(testHash(3))...)},
			want: []string{testHash(1), testHash(2), testHash(3)},
		},
		{
			name: "run without stats",
			info: BuildInfo{NinjaRunInfo: append([]NinjaRunInfo{{}}, failures(testHash(1))...)},
			want: []string{testHash(1)},
		},
		{
			name: "same hash twice",
			info: BuildInfo{NinjaLog: testHash(1), WrapLog: testHash(1), NinjaRunInfo: failures(testHash(2), testHash(2))},
			want: []string{testHash(1), testHash(2)},
		},
		{
			name: "not a hash",
			info: BuildInfo{NinjaLog: entities.ZeroHash.String(), WrapLog: "log", NinjaRunInfo: failures("", "abc", entities.ZeroHash.String())},
		},
		{
			name: "left out",
			info: BuildInfo{
				BuildStartData: BuildStartData{MountDetails: testHash(1), RootBegin: testHash(2)},
				BuildStart:     testHash(3),
				RootEnd:        testHash(4),
				NinjaRunInfo: []NinjaRunInfo{{
					NinjaStats:  &NinjaStats{Failures: []NinjaFailure{{Req: testHash(5)}}},
					BuildsFiles: map[string]string{"build.ninja": testHash(6)},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, h := range tt.info.Evidence() {
				got = append(got, h.String())
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestBuildInfo_EvidenceLimit(t *testing.T) {
	stats := &NinjaStats{}
	for i := range maxEvidenceFailures + 5 {
		stats.Failures = append(stats.Failures, NinjaFailure{Resp: testHash(i + 10)})
	}
	info := &BuildInfo{NinjaLog: testHash(1), NinjaRunInfo: []NinjaRunInfo{{NinjaStats: stats}}}

	got := info.Evidence()
	require.Len(t, got, 1+maxEvidenceFailures)
	require.Equal(t, testHash(1), got[0].String())
	require.Equal(t, testHash(10), got[1].String())
}
