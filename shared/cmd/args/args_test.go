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

package args

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHidePassword(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "separate value",
			args: []string{"abfs", "mount", "--manifest-server-password", "secret", "mnt"},
			want: []string{"abfs", "mount", "--manifest-server-password", "***", "mnt"},
		},
		{
			name: "value after equals sign",
			args: []string{"abfs", "mount", "--manifest-server-password=a=secret", "mnt"},
			want: []string{"abfs", "mount", "--manifest-server-password=***", "mnt"},
		},
		{
			name: "given twice",
			args: []string{"--manifest-server-password=secret", "--manifest-server-password", "secret"},
			want: []string{"--manifest-server-password=***", "--manifest-server-password", "***"},
		},
		{
			name: "last argument without a value",
			args: []string{"abfs", "mount", "mnt", "--manifest-server-password"},
			want: []string{"abfs", "mount", "mnt", "--manifest-server-password"},
		},
		{
			name: "no password",
			args: []string{"abfs", "mount", "--manifest-server-username", "me", "-b", "main", "mnt"},
			want: []string{"abfs", "mount", "--manifest-server-username", "me", "-b", "main", "mnt"},
		},
		{
			name: "same text in another flag",
			args: []string{"--smart-tag", "secret", "--branch=--manifest-server-password=x", "--manifest-server-password", "secret"},
			want: []string{"--smart-tag", "secret", "--branch=--manifest-server-password=x", "--manifest-server-password", "***"},
		},
		{
			name: "flag name as the value of another flag",
			args: []string{"--smart-tag", "--manifest-server-password", "--manifest-server-password", "secret"},
			want: []string{"--smart-tag", "--manifest-server-password", "***", "***"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := slices.Clone(tt.args)
			require.Equal(t, tt.want, HidePassword(tt.args))
			// The daemon is started again with the original arguments.
			require.Equal(t, orig, tt.args)
		})
	}
}
