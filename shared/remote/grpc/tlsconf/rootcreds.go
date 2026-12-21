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

package tlsconf

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"

	"google.golang.org/grpc/credentials"

	"github.com/google/abfs/shared/reload"
)

// reloadingRootCreds are client credentials that read the root CA file again when it changes. A
// tls.Config has no callback for its root certificates, so each handshake gets its own. The
// server name is in the embedded credentials, from which gRPC takes the authority.
type reloadingRootCreds struct {
	credentials.TransportCredentials
	roots *reload.Reloader[*x509.CertPool]
}

func newReloadingRootCreds(rootCAFile, serverName string) (credentials.TransportCredentials, error) {
	roots, err := reload.New(fmt.Sprintf("root CA file %s", rootCAFile), func() (*x509.CertPool, error) {
		return loadCertPool(rootCAFile)
	})
	if err != nil {
		return nil, err
	}
	return &reloadingRootCreds{
		TransportCredentials: credentials.NewTLS(&tls.Config{ServerName: serverName}),
		roots:                roots,
	}, nil
}

// ClientHandshake implements credentials.TransportCredentials.
func (c *reloadingRootCreds) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	creds := credentials.NewTLS(&tls.Config{RootCAs: c.roots.Get()})
	return creds.ClientHandshake(ctx, authority, rawConn)
}

// Clone implements credentials.TransportCredentials.
func (c *reloadingRootCreds) Clone() credentials.TransportCredentials {
	return &reloadingRootCreds{
		TransportCredentials: c.TransportCredentials.Clone(),
		roots:                c.roots,
	}
}
