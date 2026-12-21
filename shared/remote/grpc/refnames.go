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

package grpc

import (
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxNameLength is far above the names in use. It keeps a line of the file-based backend, which has a
// project and a ref, short enough for an older server to read.
const maxNameLength = 4096

// checkRefPath refuses a "." or ".." part in the names of refs. The file-based backend joins the
// project and the ref to a path, so such a name reaches another ref than the one that was checked.
// It also refuses control characters, with which a name can add lines to the server log.
func checkRefPath(server, project string, refs ...string) error {
	for _, name := range append([]string{server, project}, refs...) {
		for part := range strings.SplitSeq(name, "/") {
			if part == "." || part == ".." {
				return status.Errorf(codes.InvalidArgument, "invalid name %q: it has the part %q", name, part)
			}
		}
		if strings.ContainsFunc(name, isControl) {
			return status.Errorf(codes.InvalidArgument, "invalid name %q: it has a control character", name)
		}
	}
	return nil
}

// checkNewRef refuses the names of a ref that a backend can't keep apart from others. The file-based
// backend reads a line with the project, the hash and the ref for each ref when it starts.
func checkNewRef(server, project, ref string) error {
	for _, name := range []string{server, project, ref} {
		if len(name) > maxNameLength {
			return status.Errorf(codes.InvalidArgument, "invalid name %.50q...: it has %d bytes, and the limit is %d", name, len(name), maxNameLength)
		}
	}
	if err := checkRefPath(server, project, ref); err != nil {
		return err
	}
	if strings.Contains(project, " ") {
		return status.Errorf(codes.InvalidArgument, "invalid project %q: it has a space", project)
	}
	if ref == "" {
		return status.Error(codes.InvalidArgument, "the name of a ref is empty")
	}
	return nil
}

// isControl reports the control characters that git refuses in a ref too.
func isControl(r rune) bool {
	return r < ' ' || r == 0x7f
}
