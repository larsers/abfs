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

package sisocache

import (
	"errors"
	"fmt"

	"github.com/google/abfs/shared/entities"
)

var (
	errNoEnvironment = errors.New("the environment of the client is not known")
	// errInvalidMessage is for messages that no result can have. The client has to send something else.
	errInvalidMessage = errors.New("invalid message")
)

// ErrRefused is why a result must not be stored. Trying again cannot help.
type ErrRefused struct { //nolint:errname // named as remote.ErrObjectLinkValidation
	reason string
	err    error
}

var _ error = (*ErrRefused)(nil)

func (e *ErrRefused) Error() string {
	return e.err.Error()
}

func (e *ErrRefused) Unwrap() error {
	return e.err
}

func refuse(reason, format string, args ...any) error {
	return &ErrRefused{reason: reason, err: fmt.Errorf(format, args...)}
}

// asRefusal tells a blob that is missing or not valid from a store that does not answer.
func asRefusal(err error) error {
	var refused *ErrRefused
	switch {
	case errors.As(err, &refused):
		return err
	case entities.IsNotExist(err):
		return &ErrRefused{reason: refusedMissingBlob, err: err}
	case errors.Is(err, errInvalidMessage):
		return &ErrRefused{reason: refusedMessage, err: err}
	}
	return err
}
