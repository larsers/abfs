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

package remote

import (
	"context"
	"encoding/json"
	"fmt"
)

// RefUser asks a server for the name of the caller in refs/abfs/*/user/<name>/. It returns an empty
// string for a server without roles.
func RefUser(ctx context.Context, server RemoteProvider) (string, error) {
	who, err := server.WhoAmI(ctx)
	if err != nil {
		return "", err
	}
	var reply struct {
		RefUser string `json:"ref_user"`
	}
	if err := json.Unmarshal([]byte(who), &reply); err != nil {
		return "", fmt.Errorf("failed to decode the reply of WhoAmI: %w", err)
	}
	return reply.RefUser, nil
}
