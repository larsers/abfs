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

package authz

import (
	"fmt"

	"github.com/google/abfs/shared/loglimit"
)

// maxRefusalKeys bounds the memory, because anyone with a Google account can be refused.
const maxRefusalKeys = 1000

// newRefusalLog returns the log for refused calls. One build can send 100,000 cache entries that its
// user may not write.
func newRefusalLog() *loglimit.Log {
	return loglimit.New(maxRefusalKeys, "for which another user needs a role")
}

func (c Caller) logRefusal(needs string, err error) {
	message := "Refused: "
	if c.Audit {
		message = "Would refuse without audit: true: "
	}
	message += err.Error()
	switch {
	case c.SPIFFEID != "":
	case c.HostedDomain != "":
		message += fmt.Sprintf(" (the hosted domain of the token is %q)", c.HostedDomain)
	default:
		message += " (the token has no hosted domain)"
	}
	c.refusals.Add(fmt.Sprintf("for which %s needs %s", c.Name(), needs), message)
}
